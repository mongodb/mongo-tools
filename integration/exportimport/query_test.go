// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

//go:build integration || sharded

package exportimport

import (
	"math/rand"
	"os"
	"time"

	"github.com/mongodb/mongo-tools/common/options"
	"github.com/mongodb/mongo-tools/common/testopts"
	"github.com/mongodb/mongo-tools/mongoexport"
	"github.com/mongodb/mongo-tools/mongoimport"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestRoundTripLimit verifies that mongoexport --limit restricts the number of
// exported documents, and that the correct documents are restored.
func (s *ExportImportSuite) TestRoundTripLimit() {
	const dbName = "mongoimport_roundtrip_limit_test"
	const collName = "data"

	s.WithCrossCluster(func(cc crossCluster) {
		sourceColl := cc.Source.Database(dbName).Collection(collName)
		docs := make([]any, 50)
		for i := range 50 {
			docs[i] = bson.D{{"a", i}}
		}
		_, err := sourceColl.InsertMany(s.Context(), docs)
		s.Require().NoError(err)

		exportToolOptions, err := testopts.ToolOptions(cc.SourceURI, testopts.HarnessAuth())
		s.Require().NoError(err)
		exportToolOptions.Namespace = &options.Namespace{DB: dbName, Collection: collName}
		me, err := mongoexport.New(mongoexport.Options{
			ToolOptions: exportToolOptions,
			OutputFormatOptions: &mongoexport.OutputFormatOptions{
				Type:       "json",
				JSONFormat: "canonical",
			},
			InputOptions: &mongoexport.InputOptions{Sort: "{a:1}", Limit: 20},
		})
		s.Require().NoError(err)
		defer me.Close()
		tmpFile, err := os.CreateTemp(s.T().TempDir(), "export-*.json")
		s.Require().NoError(err)
		n, err := me.Export(tmpFile)
		s.Require().NoError(err)
		s.Require().NoError(tmpFile.Close())
		s.Assert().EqualValues(20, n, "should export exactly 20 documents")

		s.Require().NoError(sourceColl.Drop(s.Context()))

		importToolOptions, err := testopts.ToolOptions(cc.TargetURI, testopts.HarnessAuth())
		s.Require().NoError(err)
		importToolOptions.Namespace = &options.Namespace{DB: dbName, Collection: collName}
		mi, err := mongoimport.New(mongoimport.Options{
			ToolOptions:   importToolOptions,
			InputOptions:  &mongoimport.InputOptions{File: tmpFile.Name(), ParseGrace: "stop"},
			IngestOptions: &mongoimport.IngestOptions{},
		})
		s.Require().NoError(err)
		imported, _, err := mi.ImportDocuments()
		s.Require().NoError(err)
		s.Assert().EqualValues(20, imported, "should import all 20 exported documents")

		targetColl := cc.Target.Database(dbName).Collection(collName)
		count, err := targetColl.CountDocuments(s.Context(), bson.D{})
		s.Require().NoError(err)
		s.Assert().EqualValues(20, count, "collection should have exactly 20 documents")
		for i := range 20 {
			c, err := targetColl.CountDocuments(s.Context(), bson.D{{"a", i}})
			s.Require().NoError(err)
			s.Assert().EqualValues(1, c, "document with a=%d should exist (first 20 by sort)", i)
		}
	})
}

// TestRoundTripQuery verifies that mongoexport --query and --queryFile filter
// export output correctly across multiple query types.
func (s *ExportImportSuite) TestRoundTripQuery() {
	const dbName = "mongoimport_roundtrip_query_test"

	s.WithCrossCluster(func(cc crossCluster) {
		basicDocs := []any{
			bson.D{{"a", 1}, {"x", bson.D{{"b", "1"}}}},
			bson.D{{"a", 2}, {"x", bson.D{{"b", "1"}, {"c", "2"}}}},
			bson.D{{"a", 1}, {"c", "1"}},
			bson.D{{"a", 2}, {"c", "2"}},
		}

		n := s.exportAndImportWithQuery(cc, dbName, basicDocs, `{"a":3}`, "")
		s.Assert().EqualValues(0, n, "query matching nothing should export 0 docs")

		n = s.exportAndImportWithQuery(cc, dbName, basicDocs, `{"a":1,"c":"1"}`, "")
		s.Assert().EqualValues(1, n, "query matching one doc should export 1 doc")

		queryFile, err := os.CreateTemp(s.T().TempDir(), "query-*.json")
		s.Require().NoError(err)
		_, err = queryFile.WriteString(`{"a":1,"c":"1"}`)
		s.Require().NoError(err)
		s.Require().NoError(queryFile.Close())
		n = s.exportAndImportWithQuery(cc, dbName, basicDocs, "", queryFile.Name())
		s.Assert().EqualValues(1, n, "queryFile matching one doc should export 1 doc")

		n = s.exportAndImportWithQuery(cc, dbName, basicDocs, `{"a":2,"x.c":"2"}`, "")
		s.Assert().EqualValues(1, n, "query on embedded doc field should export 1 doc")

		n = s.exportAndImportWithQuery(cc, dbName, basicDocs, `{}`, "")
		s.Assert().EqualValues(4, n, "empty query should export all 4 docs")

		// TOOLS-469: extended JSON date query with $numberLong
		dateDocs := []any{
			bson.D{
				{"a", 1},
				{
					"x",
					bson.NewDateTimeFromTime(
						time.Date(2014, 12, 11, 13, 52, 39, 498000000, time.UTC),
					),
				},
				{
					"y",
					bson.NewDateTimeFromTime(
						time.Date(2014, 12, 13, 13, 52, 39, 498000000, time.UTC),
					),
				},
			},
		}
		dateQueryNumberLong := `{
		"x": {
			"$gt": {"$date": {"$numberLong": "1418305949498"}},
			"$lt": {"$date": {"$numberLong": "1418305979498"}}
		},
		"y": {
			"$gt": {"$date": {"$numberLong": "1418478749498"}},
			"$lt": {"$date": {"$numberLong": "1418478769498"}}
		}
	}`
		n = s.exportAndImportWithQuery(cc, dbName, dateDocs, dateQueryNumberLong, "")
		s.Assert().EqualValues(1, n, "extended JSON date query should export 1 doc")

		// TOOLS-530: date query with ISO string format
		n = s.exportAndImportWithQuery(
			cc,
			dbName,
			dateDocs,
			`{"x":{"$gt":{"$date":"2014-12-11T13:52:39.3Z"},"$lt":{"$date":"2014-12-11T13:52:39.5Z"}}}`,
			"",
		)
		s.Assert().EqualValues(1, n, "ISO date string query should export 1 doc")
	})
}

// TestRoundTripSortAndSkip verifies that mongoexport --sort and --skip
// correctly affect which documents are exported.
func (s *ExportImportSuite) TestRoundTripSortAndSkip() {
	const dbName = "mongoimport_roundtrip_sortskip_test"
	const collName = "data"

	s.WithCrossCluster(func(cc crossCluster) {
		sourceColl := cc.Source.Database(dbName).Collection(collName)
		docs := make([]any, 50)
		for i := range 50 {
			docs[i] = bson.D{{"a", i}}
		}
		rand.Shuffle(len(docs), func(i, j int) {
			docs[i], docs[j] = docs[j], docs[i]
		})

		_, err := sourceColl.InsertMany(s.Context(), docs)
		s.Require().NoError(err)

		exportToolOptions, err := testopts.ToolOptions(cc.SourceURI, testopts.HarnessAuth())
		s.Require().NoError(err)
		exportToolOptions.Namespace = &options.Namespace{DB: dbName, Collection: collName}
		me, err := mongoexport.New(mongoexport.Options{
			ToolOptions: exportToolOptions,
			OutputFormatOptions: &mongoexport.OutputFormatOptions{
				Type: "json", JSONFormat: "relaxed",
			},
			InputOptions: &mongoexport.InputOptions{Sort: "{a:1}", Skip: 20},
		})
		s.Require().NoError(err)
		defer me.Close()
		tmpFile, err := os.CreateTemp(s.T().TempDir(), "export-*.json")
		s.Require().NoError(err)
		n, err := me.Export(tmpFile)
		s.Require().NoError(err)
		s.Require().NoError(tmpFile.Close())
		s.Assert().EqualValues(30, n, "should export 30 documents after skipping 20")

		s.Require().NoError(sourceColl.Drop(s.Context()))

		importToolOptions, err := testopts.ToolOptions(cc.TargetURI, testopts.HarnessAuth())
		s.Require().NoError(err)
		importToolOptions.Namespace = &options.Namespace{DB: dbName, Collection: collName}
		mi, err := mongoimport.New(mongoimport.Options{
			ToolOptions:   importToolOptions,
			InputOptions:  &mongoimport.InputOptions{File: tmpFile.Name(), ParseGrace: "stop"},
			IngestOptions: &mongoimport.IngestOptions{},
		})
		s.Require().NoError(err)
		imported, _, err := mi.ImportDocuments()
		s.Require().NoError(err)
		s.Assert().EqualValues(30, imported, "should import all 30 exported documents")

		targetColl := cc.Target.Database(dbName).Collection(collName)
		count, err := targetColl.CountDocuments(s.Context(), bson.D{})
		s.Require().NoError(err)
		s.Assert().EqualValues(30, count, "collection should have 30 documents")
		for i := range 30 {
			c, err := targetColl.CountDocuments(s.Context(), bson.D{{"a", i + 20}})
			s.Require().NoError(err)
			s.Assert().EqualValues(1, c, "document with a=%d should exist", i+20)
		}
	})
}

// TestRoundTripSortSkipAndLimit verifies that mongoexport passes a compound
// --sort through whole, down to the direction of its second key, and that it
// combines with --skip and --limit. Only the second key makes the answer
// deterministic: sorting on a alone leaves the two a=3 documents in either
// order, so a mongoexport that dropped the key would be flaky here rather than
// reliably wrong, and one that flipped its direction selects a=3,b=4.
//
// The other two sort/skip/limit round trips in this file use a single ascending
// key, and one of --skip or --limit but not both.
func (s *ExportImportSuite) TestRoundTripSortSkipAndLimit() {
	const dbName = "mongoimport_roundtrip_sortskiplimit_test"
	const collName = "data"

	s.WithCrossCluster(func(cc crossCluster) {
		sourceColl := cc.Source.Database(dbName).Collection(collName)
		_, err := sourceColl.InsertMany(s.Context(), []any{
			bson.D{{"a", 1}, {"b", 1}},
			bson.D{{"a", 1}, {"b", 2}},
			bson.D{{"a", 2}, {"b", 3}},
			bson.D{{"a", 2}, {"b", 3}},
			bson.D{{"a", 3}, {"b", 4}},
			bson.D{{"a", 3}, {"b", 5}},
		})
		s.Require().NoError(err)

		exportToolOptions, err := testopts.ToolOptions(cc.SourceURI, testopts.HarnessAuth())
		s.Require().NoError(err)
		exportToolOptions.Namespace = &options.Namespace{DB: dbName, Collection: collName}
		me, err := mongoexport.New(mongoexport.Options{
			ToolOptions: exportToolOptions,
			OutputFormatOptions: &mongoexport.OutputFormatOptions{
				Type: "json", JSONFormat: "relaxed",
			},
			InputOptions: &mongoexport.InputOptions{Sort: "{a:1, b:-1}", Skip: 4, Limit: 1},
		})
		s.Require().NoError(err)
		defer me.Close()
		tmpFile, err := os.CreateTemp(s.T().TempDir(), "export-*.json")
		s.Require().NoError(err)
		n, err := me.Export(tmpFile)
		s.Require().NoError(err)
		s.Require().NoError(tmpFile.Close())
		s.Assert().
			EqualValues(1, n, "should export the single document left after the skip and limit")

		s.Require().NoError(sourceColl.Drop(s.Context()))

		importToolOptions, err := testopts.ToolOptions(cc.TargetURI, testopts.HarnessAuth())
		s.Require().NoError(err)
		importToolOptions.Namespace = &options.Namespace{DB: dbName, Collection: collName}
		mi, err := mongoimport.New(mongoimport.Options{
			ToolOptions:   importToolOptions,
			InputOptions:  &mongoimport.InputOptions{File: tmpFile.Name(), ParseGrace: "stop"},
			IngestOptions: &mongoimport.IngestOptions{},
		})
		s.Require().NoError(err)
		defer mi.Close()
		imported, _, err := mi.ImportDocuments()
		s.Require().NoError(err)
		s.Assert().EqualValues(1, imported, "should import the one exported document")

		targetColl := cc.Target.Database(dbName).Collection(collName)
		count, err := targetColl.CountDocuments(s.Context(), bson.D{})
		s.Require().NoError(err)
		s.Assert().EqualValues(1, count, "collection should have exactly one document")

		var got struct {
			A int `bson:"a"`
			B int `bson:"b"`
		}
		s.Require().NoError(targetColl.FindOne(s.Context(), bson.D{}).Decode(&got))
		s.Assert().Equal(3, got.A, "the restored document has the a the skip and limit select")
		s.Assert().
			Equal(5, got.B, "the restored document has the b the descending sort on b selects")
	})
}

func (s *ExportImportSuite) exportAndImportWithQuery(
	cc crossCluster,
	dbName string,
	sourceDocs []any,
	query, queryFile string,
) int64 {
	sourceDB := cc.Source.Database(dbName)
	targetDB := cc.Target.Database(dbName)
	s.Require().NoError(sourceDB.Collection("source").Drop(s.Context()))
	s.Require().NoError(targetDB.Collection("dest").Drop(s.Context()))
	if len(sourceDocs) > 0 {
		_, err := sourceDB.Collection("source").InsertMany(s.Context(), sourceDocs)
		s.Require().NoError(err)
	}
	exportToolOptions, err := testopts.ToolOptions(cc.SourceURI, testopts.HarnessAuth())
	s.Require().NoError(err)
	exportToolOptions.Namespace = &options.Namespace{DB: dbName, Collection: "source"}
	me, err := mongoexport.New(mongoexport.Options{
		ToolOptions: exportToolOptions,
		OutputFormatOptions: &mongoexport.OutputFormatOptions{
			Type: "json", JSONFormat: "relaxed",
		},
		InputOptions: &mongoexport.InputOptions{Query: query, QueryFile: queryFile},
	})
	s.Require().NoError(err)
	defer me.Close()
	tmpFile, err := os.CreateTemp(s.T().TempDir(), "export-*.json")
	s.Require().NoError(err)
	_, err = me.Export(tmpFile)
	s.Require().NoError(err)
	s.Require().NoError(tmpFile.Close())

	importToolOptions, err := testopts.ToolOptions(cc.TargetURI, testopts.HarnessAuth())
	s.Require().NoError(err)
	importToolOptions.Namespace = &options.Namespace{DB: dbName, Collection: "dest"}
	mi, err := mongoimport.New(mongoimport.Options{
		ToolOptions:   importToolOptions,
		InputOptions:  &mongoimport.InputOptions{File: tmpFile.Name(), ParseGrace: "stop"},
		IngestOptions: &mongoimport.IngestOptions{},
	})
	s.Require().NoError(err)
	_, _, err = mi.ImportDocuments()
	s.Require().NoError(err)

	n, err := targetDB.Collection("dest").CountDocuments(s.Context(), bson.D{})
	s.Require().NoError(err)
	return n
}
