// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

package mongorestore

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/mongodb/mongo-tools/common/bsonutil"
	"github.com/mongodb/mongo-tools/common/db"
	"github.com/mongodb/mongo-tools/common/idx"
	"github.com/mongodb/mongo-tools/common/intents"
	"github.com/mongodb/mongo-tools/common/log"
	"github.com/mongodb/mongo-tools/common/options"
	"github.com/mongodb/mongo-tools/common/progress"
	"github.com/mongodb/mongo-tools/common/util"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	mopt "go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/xoptions"
)

const (
	// batchByteLimit matches db.BufferedBulkInserter's wire message byte limit
	// (MAX_MESSAGE_SIZE_BYTES - 1 MiB) so each docBatch flushes in a single BulkWrite.
	batchByteLimit = db.MAX_MESSAGE_SIZE_BYTES - 1024*1024

	// initialBatchSlabBytes is the starting slab capacity for a docBatch; slabs grow on demand
	// and are reused across batches up to maxPooledBatchSlabBytes.
	initialBatchSlabBytes = 64 * 1024

	// maxPooledBatchSlabBytes caps retained slab capacity so outlier multi-MiB document
	// batches are released to GC instead of pinning tens of MiB per worker.
	maxPooledBatchSlabBytes = 4 * 1024 * 1024
)

type docBatch struct {
	slab []byte
	ends []int
}

func (b *docBatch) reset() {
	if cap(b.slab) > maxPooledBatchSlabBytes {
		b.slab = nil
	} else {
		b.slab = b.slab[:0]
	}
	b.ends = b.ends[:0]
}

// Result encapsulates the outcome of a particular restore attempt.
type Result struct {
	Successes int64
	Failures  int64
	Err       error
}

// log pretty-prints the result, associated with restoring the given namespace.
func (result *Result) log(ns string) {
	log.Logvf(log.Always, "finished restoring %#q (%v %v, %v %v)",
		ns, result.Successes, util.Pluralize(int(result.Successes), "document", "documents"),
		result.Failures, util.Pluralize(int(result.Failures), "failure", "failures"))
}

// combineWith sums the successes and failures from both results and the overwrites the existing Err with the Err from
// the provided result.
func (result *Result) combineWith(other Result) {
	result.Successes += other.Successes
	result.Failures += other.Failures
	result.Err = other.Err
}

// withErr returns a copy of the current result with the provided error.
func (result Result) withErr(err error) Result {
	result.Err = err
	return result
}

func NewResultFromBulkResult(result *mongo.BulkWriteResult, err error) Result {
	if result == nil {
		return Result{}
	}

	nSuccess := result.InsertedCount
	var nFailure int64

	// if a write concern error is encountered, the failure count may be inaccurate.
	if bwe, ok := err.(mongo.BulkWriteException); ok {
		nFailure = int64(len(bwe.WriteErrors))
	}

	return Result{nSuccess, nFailure, err}
}

func (restore *MongoRestore) RestoreIndexes() error {
	log.Logvf(
		log.DebugLow,
		"building indexes up to %v collections in parallel",
		restore.OutputOptions.NumParallelCollections,
	)

	namespaceQueue := restore.indexCatalog.Queue()

	if restore.OutputOptions.NumParallelCollections > 0 {
		errChan := make(chan error)

		// start a goroutine for each job thread
		for i := 0; i < restore.OutputOptions.NumParallelCollections; i++ {
			go func(id int) {
				log.Logvf(log.DebugHigh, "starting index build routine with id=%v", id)
				for {
					namespace := namespaceQueue.Pop()
					if namespace == nil {
						log.Logvf(
							log.DebugHigh,
							"ending index build routine with id=%v, no more work to do",
							id,
						)
						errChan <- nil // done
						return
					}
					err := restore.RestoreIndexesForNamespace(namespace)
					if err != nil {
						errChan <- err
						return
					}
				}
			}(i)
		}

		// wait until all goroutines are done or one of them errors out
		for i := 0; i < restore.OutputOptions.NumParallelCollections; i++ {
			err := <-errChan
			if err != nil {
				// Return first error we encounter
				return err
			}
		}
		return nil
	}

	// single-threaded
	for {
		namespace := namespaceQueue.Pop()
		if namespace == nil {
			break
		}
		err := restore.RestoreIndexesForNamespace(namespace)
		if err != nil {
			return err
		}
	}
	return nil
}

func (restore *MongoRestore) RestoreIndexesForNamespace(namespace *options.Namespace) error {
	namespaceString := fmt.Sprintf("%s.%s", namespace.DB, namespace.Collection)
	indexesFull := restore.indexCatalog.GetIndexes(namespace.DB, namespace.Collection)

	// The default _id index is created along with the collection,
	// so we do not build that index here. We could try to submit it
	// and tolerate errors, but since we create the indexes in batch
	// that would significantly complicate the logic.
	indexes, err := removeDefaultIdIndex(indexesFull)
	if err != nil {
		return fmt.Errorf(
			"failed to remove default _id index from indexes list (%+v): %w",
			indexesFull,
			err,
		)
	}

	if len(indexes) > 0 && !restore.OutputOptions.NoIndexRestore {
		for _, index := range indexes {
			if addedOpts := index.EnsureIndexVersions(); len(addedOpts) != 0 {
				optNames := slices.Sorted(maps.Keys(addedOpts))

				for _, optName := range optNames {
					log.Logvf(
						log.Info,
						"index %#q (%v) lacks %#q; inferring %#q",
						index.Options["name"],
						index.Key,
						optName,
						addedOpts[optName],
					)
				}
			}
		}

		log.Logvf(log.Always, "restoring indexes for collection %#q from metadata", namespaceString)
		if restore.OutputOptions.ConvertLegacyIndexes {
			indexes = restore.convertLegacyIndexes(indexes, namespaceString)
		}
		for _, index := range indexes {
			// A v:1 index dumped from a 9.0+ server carries a redundant simple collation that the
			// server refuses to create alongside v:1; strip it before building the index.
			stripSimpleCollation(index.Options)
			log.Logvf(log.Always, "index: %#v", index)
		}
		err = restore.CreateIndexes(namespace.DB, namespace.Collection, indexes)
		if err != nil {
			return fmt.Errorf(
				"%s: error creating indexes for %s: %v",
				namespaceString,
				namespaceString,
				err,
			)
		}
	} else {
		log.Logvf(log.Always, "no indexes to restore for collection %#q", namespaceString)
	}

	return nil
}

func removeDefaultIdIndex(indexes []*idx.IndexDocument) ([]*idx.IndexDocument, error) {
	var defaultIdIndexAt *int

	for i, index := range indexes {
		if index.IsDefaultIdIndex() {
			if defaultIdIndexAt != nil {
				return nil, fmt.Errorf("Found second default _id index (%+v)", indexes)
			}

			var i2 = i
			defaultIdIndexAt = &i2
		}
	}

	if defaultIdIndexAt != nil {
		indexes = slices.Delete(indexes, *defaultIdIndexAt, 1+*defaultIdIndexAt)
	}

	return indexes, nil
}

func (restore *MongoRestore) PopulateMetadataForIntents() error {
	intents := restore.manager.NormalIntents()

	for _, intent := range intents {
		var metadata *Metadata
		if intent.MetadataFile != nil {
			err := intent.MetadataFile.Open()
			if err != nil {
				return fmt.Errorf(
					"could not open metadata file %v: %v",
					intent.MetadataLocation,
					err,
				)
			}
			defer intent.MetadataFile.Close()

			log.Logvf(
				log.Always,
				"reading metadata for %#q from %#q",
				intent.Namespace(),
				intent.MetadataLocation,
			)
			metadataJSON, err := io.ReadAll(intent.MetadataFile)
			if err != nil {
				return fmt.Errorf(
					"error reading metadata from %v: %v",
					intent.MetadataLocation,
					err,
				)
			}
			metadata, err = restore.MetadataFromJSON(metadataJSON)
			if err != nil {
				return fmt.Errorf(
					"error parsing metadata from %v: %v",
					intent.MetadataLocation,
					err,
				)
			}
			if metadata != nil {
				intent.Options = metadata.Options

				for _, indexDefinition := range metadata.Indexes {
					restore.indexCatalog.AddIndex(intent.DB, intent.C, indexDefinition)
				}

				_, err := bsonutil.FindValueByKey("timeseries", &intent.Options)
				if err == nil {
					intent.Type = "timeseries"
				}

				restore.indexCatalog.SetCollation(intent.DB, intent.C, intent.HasSimpleCollation())

				if restore.OutputOptions.PreserveUUID {
					if metadata.UUID == "" {
						log.Logvf(
							log.Always,
							"--preserveUUID used but no UUID found in %#q, generating new UUID for %#q",
							intent.MetadataLocation,
							intent.Namespace(),
						)
					}
					intent.UUID = metadata.UUID
				}
			}
		}
	}
	return nil
}

// RestoreIntents iterates through all of the intents stored in the IntentManager, and restores them.
func (restore *MongoRestore) RestoreIntents() Result {
	log.Logvf(
		log.DebugLow,
		"restoring up to %v collections in parallel",
		restore.OutputOptions.NumParallelCollections,
	)

	if restore.OutputOptions.NumParallelCollections > 0 {
		resultChan := make(chan Result)

		// start a goroutine for each job thread
		for i := 0; i < restore.OutputOptions.NumParallelCollections; i++ {
			go func(id int) {
				var workerResult Result
				log.Logvf(log.DebugHigh, "starting restore routine with id=%v", id)
				var ioBuf []byte
				for {
					intent := restore.manager.Pop()
					if intent == nil {
						log.Logvf(
							log.DebugHigh,
							"ending restore routine with id=%v, no more work to do",
							id,
						)
						resultChan <- workerResult // done
						return
					}
					if fileNeedsIOBuffer, ok := intent.BSONFile.(intents.FileNeedsIOBuffer); ok {
						if ioBuf == nil {
							ioBuf = make([]byte, db.MaxBSONSize)
						}
						fileNeedsIOBuffer.TakeIOBuffer(ioBuf)
					}
					result := restore.RestoreIntent(intent)
					result.log(intent.Namespace())
					workerResult.combineWith(result)
					if result.Err != nil {
						resultChan <- workerResult.withErr(fmt.Errorf("%v: %v", intent.Namespace(), result.Err))
						return
					}
					restore.manager.Finish(intent)
					if fileNeedsIOBuffer, ok := intent.BSONFile.(intents.FileNeedsIOBuffer); ok {
						fileNeedsIOBuffer.ReleaseIOBuffer()
					}

				}
			}(i)
		}

		var totalResult Result
		// wait until all goroutines are done or one of them errors out
		for i := 0; i < restore.OutputOptions.NumParallelCollections; i++ {
			result := <-resultChan
			totalResult.combineWith(result)
			if totalResult.Err != nil {
				return totalResult
			}
		}
		return totalResult
	}

	var totalResult Result
	// single-threaded
	for {
		intent := restore.manager.Pop()
		if intent == nil {
			break
		}
		result := restore.RestoreIntent(intent)
		result.log(intent.Namespace())
		totalResult.combineWith(result)
		if result.Err != nil {
			return totalResult.withErr(fmt.Errorf("%v: %v", intent.Namespace(), result.Err))
		}
		restore.manager.Finish(intent)
	}
	return totalResult
}

// RestoreIntent attempts to restore a given intent into MongoDB.
func (restore *MongoRestore) RestoreIntent(intent *intents.Intent) Result {
	collectionExists, err := restore.CollectionExists(intent.DB, intent.C)
	if err != nil {
		return Result{Err: fmt.Errorf("error reading database: %v", err)}
	}

	if !restore.OutputOptions.Drop && collectionExists {
		log.Logvf(
			log.Always,
			"restoring to existing collection %#q without dropping",
			intent.Namespace(),
		)
	}

	if restore.OutputOptions.Drop {
		if collectionExists {
			if strings.HasPrefix(intent.C, "system.") {
				log.Logvf(
					log.Always,
					"cannot drop system collection %#q, skipping",
					intent.Namespace(),
				)
			} else {
				log.Logvf(
					log.Always,
					"dropping collection %#q before restoring",
					intent.Namespace(),
				)
				err = restore.DropCollection(intent)
				if err != nil {
					return Result{Err: err} // no context needed
				}
				collectionExists = false
			}
		} else {
			log.Logvf(
				log.DebugLow,
				"collection %#q doesn't exist, skipping drop command",
				intent.Namespace(),
			)
		}
	}

	logMessageSuffix := "using options from metadata"

	// first create the collection with options from the metadata file
	uuid := intent.UUID
	options := intent.Options
	if len(options) == 0 {
		logMessageSuffix = "with no metadata"
	}

	var isClustered bool
	clusteredIndex, err := bsonutil.FindValueByKey("clusteredIndex", &options)
	if err == nil && clusteredIndex != nil {
		isClustered = true
	}

	// Clustered collections already have their _id index.
	if !isClustered {
		// The only way to specify options on the idIndex is at collection creation time.
		IDIndex := restore.indexCatalog.GetIndex(intent.DB, intent.C, "_id_")
		if IDIndex != nil {
			// Remove the index version (to use the default) unless otherwise specified.
			// If preserving UUID, we have to create a collection via
			// applyops, which requires the "v" key.
			if !restore.OutputOptions.KeepIndexVersion && !restore.OutputOptions.PreserveUUID {
				delete(IDIndex.Options, "v")
			}
			// A v:1 _id index dumped from a 9.0+ server carries a redundant simple collation
			// that the server refuses to create alongside v:1; strip it before creating.
			stripSimpleCollation(IDIndex.Options)
			IDIndex.Options["ns"] = intent.Namespace()

			// If the collection has an idIndex, then we are about to create it, so
			// ignore the value of autoIndexId.
			for j, opt := range options {
				if opt.Key == "autoIndexId" {
					options = append(options[:j], options[j+1:]...)
				}
			}

			options = append(options, bson.E{"idIndex", *IDIndex})
		}
	}

	if restore.OutputOptions.NoOptionsRestore {
		log.Logv(log.Info, "not restoring collection options")
		logMessageSuffix = "with no collection options"
		options = nil
	}

	if !collectionExists {
		log.Logvf(log.Info, "creating collection %#q %s", intent.Namespace(), logMessageSuffix)
		log.Logvf(log.DebugHigh, "using collection options: %#v", options)
		err = restore.CreateCollection(intent, options, uuid)
		if err != nil {
			return Result{
				Err: fmt.Errorf("error creating collection %v: %v", intent.Namespace(), err),
			}
		}
		restore.addToKnownCollections(intent)
	} else {
		log.Logvf(
			log.Info,
			"collection %#q already exists - skipping collection create",
			intent.Namespace(),
		)
	}

	var result Result
	if intent.BSONFile != nil {
		err = intent.BSONFile.Open()
		if err != nil {
			return Result{Err: err}
		}
		defer intent.BSONFile.Close()

		log.Logvf(log.Always, "restoring %#q from %#q", intent.DataNamespace(), intent.Location)

		bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(intent.BSONFile))
		defer bsonSource.Close()

		result = restore.RestoreCollectionToDB(
			intent.DB,
			intent.DataCollection(),
			bsonSource,
			intent.BSONFile,
			intent.Size,
			intent.Type,
		)
		if result.Err != nil {
			result.Err = fmt.Errorf("error restoring from %v: %v", intent.Location, result.Err)
			return result
		}
	}

	return result
}

func (restore *MongoRestore) convertLegacyIndexes(
	indexes []*idx.IndexDocument,
	ns string,
) []*idx.IndexDocument {
	// Servers 5.0+ treat unique and sparse as part of the index signature (SERVER-47657), so
	// they create same-key indexes whose options differ; only there does the dedup compare
	// options, because skipping such a pair would silently drop an index the server would have
	// kept. Older servers reject those pairs, so there the dedup keeps skipping every same-key
	// index rather than failing a restore the server cannot complete. The gate uses the binary
	// version, not the FCV, because the tools do not track the FCV; a 5.0+ server running at a
	// lower FCV instead surfaces the server's own rejection of the pair.
	compareOptions := restore.serverVersion.GTE(db.Version{5, 0, 0})

	var indexesConverted []*idx.IndexDocument
	for _, index := range indexes {
		bsonutil.ConvertLegacyIndexKeys(index.Key, ns)

		foundIdenticalIndex := false
		for _, kept := range indexesConverted {
			if !bsonutil.IsIndexKeysEqual(kept.Key, index.Key) {
				continue
			}
			if !compareOptions || indexSpecsEqual(kept, index) {
				foundIdenticalIndex = true
				break
			}
		}

		if foundIdenticalIndex {
			log.Logvf(
				log.Always,
				"index %v is a duplicate of an index kept earlier after ConvertLegacyIndexKeys, Skipping...",
				index.Options["name"],
			)
			continue
		}

		indexesConverted = append(indexesConverted, index)
	}
	return indexesConverted
}

// indexSpecsEqual reports whether two indexes with equal key patterns describe the same index:
// their options must match, except for the fields that never distinguish one index from another,
// and their partialFilterExpressions must match. Any other option difference makes the specs
// distinct, so on servers that create same-key indexes with different options the dedup keeps
// both and the server decides whether they conflict (TOOLS-4503).
func indexSpecsEqual(a, b *idx.IndexDocument) bool {
	return reflect.DeepEqual(
		indexDistinguishingOptions(a.Options),
		indexDistinguishingOptions(b.Options),
	) &&
		reflect.DeepEqual(
			normalizedPartialFilter(a.PartialFilterExpression),
			normalizedPartialFilter(b.PartialFilterExpression),
		)
}

var nonDistinguishingIndexOptions = []string{"name", "ns", "v", "background", "safe", "dropDups"}

// indexDistinguishingOptions copies an index's options in a form that mirrors how the server
// compares index specs. The fields that never distinguish one index from another are dropped:
// the server ignores the generated name, the namespace, the index version, and the legacy
// background flag when it decides whether two index specs conflict, CreateIndexes sends
// ignoreUnknownIndexOptions so the server also drops unknown legacy flags like safe, and the
// server ignores the deprecated dropDups flag. Everything else is normalized the way the server
// normalizes it: an option the server defaults to false is dropped when explicitly false, a
// numeric option widens to a float so the same number spelled int32, int64, or double in two
// metadata files compares equal, and a collation is sorted by field, since the server parses a
// collation rather than comparing it as written.
func indexDistinguishingOptions(options bson.M) bson.M {
	distinguishing := make(bson.M, len(options))
	for key, value := range options {
		if slices.Contains(nonDistinguishingIndexOptions, key) {
			continue
		}
		if isFalseDefault(key, value) {
			continue
		}
		distinguishing[key] = normalizedOptionValue(key, value)
	}
	return distinguishing
}

// isFalseDefault reports whether the option is one the server defaults to false — unique, sparse,
// hidden, or prepareUnique — and is explicitly set to false, which the server compares the same
// as the option being absent (SERVER-91562 established this for unique and sparse).
func isFalseDefault(key string, value any) bool {
	switch key {
	case "unique", "sparse", "hidden", "prepareUnique":
	default:
		return false
	}
	isFalse, isBool := value.(bool)
	return isBool && !isFalse
}

// numericIndexOptions lists the index options the server parses as numbers, so the same value
// can arrive from different metadata spellings as an int32, an int64, or a double.
var numericIndexOptions = []string{
	"2dsphereIndexVersion",
	"bits",
	"bucketSize",
	"coarsestIndexedLevel",
	"expireAfterSeconds",
	"finestIndexedLevel",
	"max",
	"min",
	"textIndexVersion",
}

// parsedDocumentOptions lists the index options that hold documents the server parses rather
// than comparing as written, so their top-level field order never distinguishes two indexes.
// All of their fields are scalars, so sorting the top level cannot equate different documents.
var parsedDocumentOptions = []string{"collation", "wildcardProjection"}

// normalizedOptionValue canonicalizes an option value the server parses rather than comparing
// literally: numeric options widen to float64, and the parsed document options are sorted by
// field.
func normalizedOptionValue(key string, value any) any {
	if slices.Contains(numericIndexOptions, key) {
		if number, isNumber := numericValue(value); isNumber {
			return number
		}
	}
	if slices.Contains(parsedDocumentOptions, key) {
		if doc, isDoc := value.(bson.D); isDoc {
			return sortedDoc(doc)
		}
	}
	return value
}

// numericValue widens the number types that can hold an index option's value, including the
// plain int the tools themselves inject for an inferred 2dsphereIndexVersion. A decimal128 is
// deliberately left alone: it has no place in these options, and comparing it through its
// significand alone would equate different values, so it stays literal and any mismatch
// surfaces as a server error.
// numericValue widens the number types that can hold an index option's value, including the
// plain int the tools themselves inject for an inferred 2dsphereIndexVersion. A decimal128 is
// deliberately left alone: it has no place in these options, and comparing it through its
// significand alone would equate different values, so it stays literal and any mismatch
// surfaces as a server error.
func numericValue(value any) (float64, bool) {
	switch v := value.(type) {
	case int:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case float64:
		return v, true
	}
	return 0, false
}

// normalizedPartialFilter returns a copy of the filter with its top-level fields sorted. A
// filter's top level is an implicit conjunction of independent predicates, and the server
// reorders predicates before comparing index specs, so top-level field order never distinguishes
// two indexes. Only the top level is sorted: inside a nested document, such as a literal object
// in an equality predicate, field order is significant, and the server does not reorder array
// contents, so those comparisons stay order-sensitive and any residual difference surfaces as a
// server error rather than a silently skipped index.
func normalizedPartialFilter(filter *bson.D) *bson.D {
	if filter == nil {
		return nil
	}
	sorted := sortedDoc(*filter)
	return &sorted
}

// sortedDoc returns a copy of doc with its fields sorted by name, for comparing documents the
// server parses into a form where field order does not matter: the top level of a filter and a
// collation.
func sortedDoc(doc bson.D) bson.D {
	sorted := slices.Clone(doc)
	slices.SortStableFunc(sorted, func(x, y bson.E) int {
		return cmp.Compare(x.Key, y.Key)
	})
	return sorted
}

// stripSimpleCollation removes a redundant simple collation ({locale: "simple"}) from a v:1 index's
// options. Starting in MongoDB 9.0, listIndexes reports collation: {locale: "simple"} for indexes
// created without an explicit collation, whereas older servers omit it entirely. The server rejects
// creating a v:1 index that carries any collation option ("cannot create an index with the
// 'collation' option and v=1"), so a v:1 index dumped from a 9.0+ server cannot be restored as-is.
// Simple collation is the default and semantically equivalent to no collation, so dropping it for
// v:1 indexes is safe and keeps index round-trips working.
//
// This only applies to v:1 indexes: for v>=2, a simple collation may be meaningful (e.g. it is
// added deliberately so an index does not inherit a non-simple default collection collation) and
// must be preserved.
func stripSimpleCollation(options bson.M) {
	if !indexVersionIsV1(options) {
		return
	}
	if collation, ok := options["collation"]; ok && isSimpleCollation(collation) {
		delete(options, "collation")
	}
}

// indexVersionIsV1 reports whether the index's "v" option is 1. The value may be decoded as any of
// the numeric types depending on the source.
func indexVersionIsV1(options bson.M) bool {
	switch v := options["v"].(type) {
	case int:
		return v == 1
	case int32:
		return v == 1
	case int64:
		return v == 1
	case float64:
		return v == 1
	}
	return false
}

// isSimpleCollation reports whether the given collation subdocument is the simple collation
// ({locale: "simple"}). The value may be decoded as either a bson.D or bson.M depending on the
// source, so both are handled.
func isSimpleCollation(collation any) bool {
	switch c := collation.(type) {
	case bson.D:
		locale, err := bsonutil.FindValueByKey("locale", &c)
		return err == nil && locale == "simple"
	case bson.M:
		return c["locale"] == "simple"
	}
	return false
}

type bulkInserter interface {
	CanDoZeroTimestamp() bool
	InsertRaw(ctx context.Context, rawBytes []byte) (*mongo.BulkWriteResult, error)
	TryFlush(ctx context.Context) (*mongo.BulkWriteResult, error)
	ResetBulk()
}

// RestoreCollectionToDB pipes the given BSON data into the database.
// Returns the number of documents restored and any errors that occurred.
func (restore *MongoRestore) RestoreCollectionToDB(
	dbName, colName string,
	bsonSource *db.DecodedBSONSource,
	file PosReader,
	fileSize int64,
	collectionType string,
) Result {
	session, err := restore.SessionProvider.GetSession()
	if err != nil {
		return Result{Err: fmt.Errorf("error establishing connection: %v", err)}
	}

	collection := session.Database(dbName).Collection(colName)

	return restore.restoreCollection(
		dbName,
		colName,
		bsonSource,
		file,
		fileSize,
		func(docLimit int) bulkInserter {
			bulk := db.NewUnorderedBufferedBulkInserter(
				collection,
				docLimit,
				restore.serverVersion,
			).
				SetOrdered(restore.OutputOptions.MaintainInsertionOrder)
			if collectionType != "timeseries" {
				bulk.SetBypassDocumentValidation(restore.OutputOptions.BypassDocumentValidation)
			}
			return bulk
		},
		func(ctx context.Context, rawDoc bson.Raw) error {
			return insertDocWithEmptyTimestamps(ctx, restore.serverVersion, collection, rawDoc)
		},
		func() error {
			logicalColName, nameErr := db.GetLogicalTimeseriesCollName(
				restore.serverVersion,
				colName,
			)
			if nameErr != nil {
				return nameErr
			}
			if collModErr := restore.EnableMixedSchemaInTimeseriesBucket(
				dbName,
				logicalColName,
			); collModErr != nil {
				return errors.Wrap(
					collModErr,
					"failed to enable mixed schema in a timeseries bucket",
				)
			}
			return nil
		},
	)
}

func (restore *MongoRestore) restoreCollection(
	dbName, colName string,
	bsonSource *db.DecodedBSONSource,
	file PosReader,
	fileSize int64,
	newBulk func(docLimit int) bulkInserter,
	insertEmptyTs func(ctx context.Context, rawDoc bson.Raw) error,
	enableMixedSchema func() error,
) Result {
	var termErr error

	watchProgressor := progress.NewCounter(fileSize)
	if restore.ProgressManager != nil {
		name := fmt.Sprintf("%v.%v", dbName, colName)
		restore.ProgressManager.Attach(name, watchProgressor)
		defer restore.ProgressManager.Detach(name)
	}

	maxInsertWorkers := restore.OutputOptions.NumInsertionWorkers
	batchDocLimit := max(restore.OutputOptions.BulkBufferSize, 1)
	batchChanCap := max(maxInsertWorkers, 2)

	batchChan := make(chan *docBatch, batchChanCap)
	freeBatches := make(chan *docBatch, batchChanCap+maxInsertWorkers+1)
	stopChan := make(chan struct{})
	resultChan := make(chan Result, maxInsertWorkers)

	initialSlabCap := min(batchDocLimit*256, initialBatchSlabBytes)
	initialEndsCap := min(batchDocLimit, 1024)

	// stream slab-backed document batches for this collection on batchChan
	go func() {
		defer close(batchChan)

		getBatch := func() *docBatch {
			select {
			case b := <-freeBatches:
				return b
			default:
				return &docBatch{
					slab: make([]byte, 0, initialSlabCap),
					ends: make([]int, 0, initialEndsCap),
				}
			}
		}
		sendBatch := func(b *docBatch) bool {
			select {
			case batchChan <- b:
				return true
			case <-stopChan:
				return false
			}
		}

		var batch *docBatch
		for {
			doc := bsonSource.LoadNext()
			if doc == nil {
				break
			}

			if restore.terminate.Load() {
				log.Logvf(log.Always, "terminating read on %#q", dbName+"."+colName)
				termErr = util.ErrTerminated
				break
			}

			if batch == nil {
				batch = getBatch()
			} else if len(batch.ends) > 0 && len(batch.slab)+len(doc) >= batchByteLimit {
				if !sendBatch(batch) {
					batch = nil
					break
				}
				batch = getBatch()
			}

			batch.slab = append(batch.slab, doc...)
			batch.ends = append(batch.ends, len(batch.slab))

			if len(batch.ends) >= batchDocLimit {
				if !sendBatch(batch) {
					batch = nil
					break
				}
				batch = nil
			}
		}

		if batch != nil && len(batch.ends) > 0 {
			sendBatch(batch)
		}
	}()

	log.Logvf(log.DebugLow, "using %v insertion workers", maxInsertWorkers)

	// Pass batchDocLimit+1 so InsertRaw buffers the batch without auto-flushing;
	// each batch is flushed explicitly via TryFlush so writeContext() is created
	// once per flush and timeseries mixed-schema retries apply to every batch.
	bulkDocLimit := batchDocLimit
	if bulkDocLimit < math.MaxInt {
		bulkDocLimit++
	}

	var warnedAboutEmptyTimestamp atomic.Bool

	for range maxInsertWorkers {
		go func() {
			var result Result

			bulk := newBulk(bulkDocLimit)
			canDoZeroTimestamp := bulk.CanDoZeroTimestamp()

			for batch := range batchChan {
				buffered := 0
				start := 0
				for _, end := range batch.ends {
					rawDoc := bson.Raw(batch.slab[start:end])
					start = end

					if restore.objCheck {
						if err := bson.Unmarshal(rawDoc, &bson.D{}); err != nil {
							bulk.ResetBulk()
							resultChan <- result.withErr(err)
							return
						}
					}

					if !canDoZeroTimestamp {
						emptyTsFields, err := FindZeroTimestamps(rawDoc)
						if err != nil {
							bulk.ResetBulk()
							resultChan <- result.withErr(errors.Wrapf(
								err,
								"failed to seek empty timestamps in document",
							))
							return
						}
						if len(emptyTsFields) > 0 {
							if !warnedAboutEmptyTimestamp.Swap(true) {
								log.Logvf(
									lo.Ternary(
										restore.OutputOptions.StopOnError,
										log.Always,
										log.DebugLow,
									),
									"Restoring document(s) with empty timestamp. mongorestore will ignore pre-existing documents without giving notice.",
								)
							}
							ctx, cancel := restore.writeContext()
							err := insertEmptyTs(ctx, rawDoc)
							cancel()

							if err != nil {
								result.combineWith(Result{0, 1, err})
							} else {
								result.combineWith(Result{1, 0, nil})
							}
							result.Err = db.FilterError(
								restore.OutputOptions.StopOnError,
								result.Err,
							)
							if result.Err != nil {
								bulk.ResetBulk()
								resultChan <- result
								return
							}
							continue
						}
					}

					bwResult, bwErr := bulk.InsertRaw(context.Background(), rawDoc)
					if bwResult != nil || bwErr != nil {
						result.combineWith(NewResultFromBulkResult(bwResult, bwErr))
						result.Err = db.FilterError(
							restore.OutputOptions.StopOnError,
							result.Err,
						)
						if result.Err != nil {
							bulk.ResetBulk()
							resultChan <- result
							return
						}
						buffered = 0
					} else {
						buffered++
					}
				}

				if buffered > 0 {
					ctx, cancel := restore.writeContext()
					bwResult, bwErr := bulk.TryFlush(ctx)
					cancel()

					if db.TimeseriesBucketNeedsMixedSchema(bwErr) {
						if err := enableMixedSchema(); err != nil {
							bulk.ResetBulk()
							resultChan <- result.withErr(err)
							return
						}
						ctx, cancel = restore.writeContext()
						bwResult, bwErr = bulk.TryFlush(ctx)
						cancel()
					}
					bulk.ResetBulk()
					result.combineWith(NewResultFromBulkResult(bwResult, bwErr))
					result.Err = db.FilterError(restore.OutputOptions.StopOnError, result.Err)
					if result.Err != nil {
						resultChan <- result
						return
					}
				}

				watchProgressor.Set(file.Pos())

				batch.reset()
				select {
				case freeBatches <- batch:
				default:
				}
			}

			resultChan <- result
		}()
	}

	var totalResult Result
	var finalErr error
	var stopOnce sync.Once
	stopReader := func() {
		stopOnce.Do(func() {
			close(stopChan)
		})
	}
	defer stopReader()

	// wait until all insert jobs finish
	for range maxInsertWorkers {
		totalResult.combineWith(<-resultChan)
		if finalErr == nil && totalResult.Err != nil {
			finalErr = totalResult.Err
			restore.terminate.Store(true)
			stopReader()
		}
	}

	if finalErr != nil {
		totalResult.Err = finalErr
	} else if err := bsonSource.Err(); err != nil {
		totalResult.Err = fmt.Errorf("reading bson input: %v", err)
	} else if termErr != nil {
		totalResult.Err = termErr
	}
	return totalResult
}

// This is here to accommodate 4.4, 4.2, and any other server versions that
// lack the `bypassEmptyTsReplacement` insert/update flag.
func insertDocWithEmptyTimestamps(
	ctx context.Context,
	serverVersion db.Version,
	collection *mongo.Collection,
	rawDoc bson.Raw,
) error {
	parsedDoc := struct {
		ID any `bson:"_id"`
	}{}

	err := bson.Unmarshal(rawDoc, &parsedDoc)

	if err != nil {
		return errors.Wrap(err, "failed to unmarshal document with empty timestamp")
	}

	opts := mopt.InsertOne()
	if serverVersion.SupportsRawData() {
		err := xoptions.SetInternalInsertOneOptions(opts, "rawData", true)
		if err != nil {
			return err
		}
	}

	// NB: insert preserves empty-timestamp _id.
	_, err = collection.InsertOne(
		ctx,
		rawDoc,
		opts,
	)
	if err != nil {
		return errors.Wrapf(
			err,
			"failed to insert document with empty timestamp (_id=%#q)",
			parsedDoc.ID,
		)
	}

	// Ideally we’d do this in a transaction with the insert, but we have
	// support standalone mongod, which can’t do transactions.
	_, err = collection.UpdateOne(
		ctx,
		bson.D{{"_id", parsedDoc.ID}},
		mongo.Pipeline{
			{
				{"$replaceRoot", bson.D{
					{"newRoot", bson.D{{"$literal", rawDoc}}},
				}},
			},
		},
	)

	if err != nil {
		return errors.Wrapf(
			err,
			"failed to fix document with empty timestamp (_id=%#q)",
			parsedDoc.ID,
		)
	}

	return nil
}
