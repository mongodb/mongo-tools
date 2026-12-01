// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

//go:build integration || sharded

package mongorestore

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mongodb/mongo-tools/common"
	"github.com/mongodb/mongo-tools/common/bsonutil"
	"github.com/mongodb/mongo-tools/common/db"
	"github.com/mongodb/mongo-tools/common/log"
	"github.com/mongodb/mongo-tools/common/options"
	"github.com/mongodb/mongo-tools/common/testopts"
	"github.com/mongodb/mongo-tools/common/testutil"
	"github.com/mongodb/mongo-tools/common/wcwrapper"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	mopt "go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/xoptions"
)

func init() {
	// bump up the verbosity to make checking debug log output possible
	log.SetVerbosity(&options.Verbosity{
		VLevel: 4,
	})
}

// getRestore builds a MongoRestore from the given command-line args, connecting as the given
// identity against the server the environment names. A shared identity is ensured first.
func getRestore(t *testing.T, auth options.Auth, additionalArgs ...string) (*MongoRestore, error) {
	testutil.EnsureSharedUser(t, auth)
	opts, err := ParseOptions(append(
		testopts.ToolCLIArgs(os.Getenv(testopts.URIEnvVar), auth),
		additionalArgs...,
	), "", "")
	if err != nil {
		return nil, fmt.Errorf("error parsing args: %v", err)
	}

	restore, err := New(opts)
	if err != nil {
		return nil, fmt.Errorf("error making new instance of mongorestore: %v", err)
	}

	return restore, nil
}

func TestDeprecatedDBAndCollectionOptions(t *testing.T) {
	// As specified in TOOLS-2363, the --db and --collection options
	// are well-defined only for restoration of a single BSON file
	Convey("The proper warning message is issued if --db and --collection "+
		"are used in a case where they are deprecated", t, func() {
		// Hacky way of looking at the application log at test-time

		// Ideally, we would be able to use some form of explicit dependency
		// injection to specify the sink for the parsing/validation log. However,
		// the validation logic here is coupled with the mongorestore.MongoRestore
		// type, which does not support such an injection.

		var buffer bytes.Buffer

		log.SetWriter(&buffer)
		defer log.SetWriter(os.Stderr)

		Convey("and no warning is issued in the well-defined case", func() {
			// No error and nothing written in the log
			args := []string{
				"testdata/hashedIndexes.bson",
				DBOption, "db1	",
				CollectionOption, "coll1",
			}

			restore, err := getRestore(t, testopts.RestoreAuth(), args...)
			if err != nil {
				t.Fatalf("Cannot bootstrap test harness: %v", err.Error())
			}
			defer restore.Close()

			// Discard anything getRestoreWithArgs logged, so the assertion covers only what
			// ParseAndValidateOptions writes.
			buffer.Reset()

			err = restore.ParseAndValidateOptions()

			So(err, ShouldBeNil)
			So(buffer.String(), ShouldBeEmpty)
		})

		Convey("and a warning is issued in the deprecated case", func() {
			// No error and some kind of warning message in the log
			args := []string{
				DBOption, "db1",
				CollectionOption, "coll1",
			}

			restore, err := getRestore(t, testopts.RestoreAuth(), args...)
			if err != nil {
				t.Fatalf("Cannot bootstrap test harness: %v", err.Error())
			}
			defer restore.Close()

			err = restore.ParseAndValidateOptions()

			So(err, ShouldBeNil)
			So(buffer.String(), ShouldContainSubstring, deprecatedDBAndCollectionsOptionsWarning)
		})
	})
}

func TestMongorestore(t *testing.T) {
	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}

	Convey("With a test MongoRestore", t, func() {
		args := []string{
			NumParallelCollectionsOption, "1",
			NumInsertionWorkersOption, "1",
		}

		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		db := session.Database("db1")
		Convey("and majority is used as the default write concern", func() {
			So(
				restore.ToolOptions.WriteConcern,
				ShouldResemble,
				wcwrapper.Majority(),
			)
		})

		c1 := db.Collection("c1") // 100 documents
		err = c1.Drop(t.Context())
		So(err, ShouldBeNil)
		c2 := db.Collection("c2") // 0 documents
		err = c2.Drop(t.Context())
		So(err, ShouldBeNil)
		c3 := db.Collection("c3") // 0 documents
		err = c3.Drop(t.Context())
		So(err, ShouldBeNil)
		c4 := db.Collection("c4") // 10 documents
		err = c4.Drop(t.Context())
		So(err, ShouldBeNil)

		Convey("and an explicit target restores from that dump directory", func() {
			restore.TargetDirectory = "testdata/testdirs"

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			So(result.Successes, ShouldEqual, 110)
			So(result.Failures, ShouldEqual, 0)

			count, err := c1.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 100)

			count, err = c4.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 10)
		})

		Convey("and an target of '-' restores from standard input", func() {
			bsonFile, err := os.Open("testdata/testdirs/db1/c1.bson")
			So(err, ShouldBeNil)

			restore.ToolOptions.Collection = "c1"
			restore.ToolOptions.DB = "db1"
			restore.InputReader = bsonFile
			restore.TargetDirectory = "-"

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			count, err := c1.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 100)
		})

		Convey("and specifying an nsExclude option", func() {
			restore.TargetDirectory = "testdata/testdirs"
			restore.NSOptions.NSExclude = make([]string, 1)
			restore.NSOptions.NSExclude[0] = "db1.c1"

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			So(result.Successes, ShouldEqual, 10)
			So(result.Failures, ShouldEqual, 0)

			count, err := c1.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 0)

			count, err = c4.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 10)
		})

		Convey("and specifying an nsInclude option", func() {
			restore.TargetDirectory = "testdata/testdirs"
			restore.NSOptions.NSInclude = make([]string, 1)
			restore.NSOptions.NSInclude[0] = "db1.c4"

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			So(result.Successes, ShouldEqual, 10)
			So(result.Failures, ShouldEqual, 0)

			count, err := c1.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 0)

			count, err = c4.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 10)
		})

		Convey("and specifying nsFrom and nsTo options", func() {
			restore.TargetDirectory = "testdata/testdirs"

			restore.NSOptions.NSFrom = make([]string, 1)
			restore.NSOptions.NSFrom[0] = "db1.c1"
			restore.NSOptions.NSTo = make([]string, 1)
			restore.NSOptions.NSTo[0] = "db1.c1renamed"

			c1renamed := db.Collection("c1renamed")
			err = c1renamed.Drop(t.Context())
			So(err, ShouldBeNil)

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			So(result.Successes, ShouldEqual, 110)
			So(result.Failures, ShouldEqual, 0)

			count, err := c1renamed.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 100)

			count, err = c4.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 10)
		})
	})
}

func TestMongoRestoreSpecialCharactersCollectionNames(t *testing.T) {
	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}

	Convey("With a test MongoRestore", t, func() {
		args := []string{
			NumParallelCollectionsOption, "1",
			NumInsertionWorkersOption, "1",
		}

		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		db := session.Database("db1")

		specialCharacterCollection := db.Collection(specialCharactersCollectionName)
		err = specialCharacterCollection.Drop(t.Context())
		So(err, ShouldBeNil)

		Convey("and --nsInclude a collection name with special characters", func() {
			restore.TargetDirectory = "testdata/specialcharacter"
			restore.NSOptions.NSInclude = make([]string, 1)
			restore.NSOptions.NSInclude[0] = "db1." + specialCharactersCollectionName

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			So(result.Successes, ShouldEqual, 1)
			So(result.Failures, ShouldEqual, 0)

			count, err := specialCharacterCollection.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 1)
		})

		Convey("and --nsExclude a collection name with special characters", func() {
			restore.TargetDirectory = "testdata/specialcharacter"
			restore.NSOptions.NSExclude = make([]string, 1)
			restore.NSOptions.NSExclude[0] = "db1." + specialCharactersCollectionName
			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			So(result.Successes, ShouldEqual, 0)
			So(result.Failures, ShouldEqual, 0)

			count, err := specialCharacterCollection.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 0)
		})

		Convey("and --nsTo a collection name without special characters "+
			"--nsFrom a collection name with special characters", func() {
			restore.TargetDirectory = "testdata/specialcharacter"
			restore.NSOptions.NSFrom = make([]string, 1)
			restore.NSOptions.NSFrom[0] = "db1." + specialCharactersCollectionName
			restore.NSOptions.NSTo = make([]string, 1)
			restore.NSOptions.NSTo[0] = "db1.aCollectionNameWithoutSpecialCharacters"

			standardCharactersCollection := db.Collection("aCollectionNameWithoutSpecialCharacters")
			err = standardCharactersCollection.Drop(t.Context())
			So(err, ShouldBeNil)

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			So(result.Successes, ShouldEqual, 1)
			So(result.Failures, ShouldEqual, 0)

			count, err := standardCharactersCollection.CountDocuments(
				t.Context(),
				bson.M{},
			)
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 1)
		})

		Convey("and --nsTo a collection name with special characters "+
			"--nsFrom a collection name with special characters", func() {
			restore.TargetDirectory = "testdata/specialcharacter"
			restore.NSOptions.NSFrom = make([]string, 1)
			restore.NSOptions.NSFrom[0] = "db1." + specialCharactersCollectionName
			restore.NSOptions.NSTo = make([]string, 1)
			restore.NSOptions.NSTo[0] = "db1.aCollectionNameWithSpećiálCharacters"

			standardCharactersCollection := db.Collection("aCollectionNameWithSpećiálCharacters")
			err = standardCharactersCollection.Drop(t.Context())
			So(err, ShouldBeNil)

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			So(result.Successes, ShouldEqual, 1)
			So(result.Failures, ShouldEqual, 0)

			count, err := standardCharactersCollection.CountDocuments(
				t.Context(),
				bson.M{},
			)
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 1)
		})
	})
}

func TestMongorestoreLongCollectionName(t *testing.T) {
	// Disabled: see TOOLS-2658
	t.Skip()

	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}
	fcv := testutil.GetFCV(session)
	if cmp, err := testutil.CompareFCV(fcv, "4.4"); err != nil || cmp < 0 {
		t.Skip("Requires server with FCV 4.4 or later")
	}

	Convey("With a test MongoRestore", t, func() {
		args := []string{
			NumParallelCollectionsOption, "1",
			NumInsertionWorkersOption, "1",
		}

		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		db := session.Database("db1")
		Convey("and majority is used as the default write concern", func() {
			So(
				restore.ToolOptions.WriteConcern,
				ShouldResemble,
				wcwrapper.Majority(),
			)
		})

		longCollection := db.Collection(longCollectionName)
		err = longCollection.Drop(t.Context())
		So(err, ShouldBeNil)

		Convey("and an explicit target restores truncated files from that dump directory", func() {
			restore.TargetDirectory = "testdata/longcollectionname"

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			So(result.Successes, ShouldEqual, 1)
			So(result.Failures, ShouldEqual, 0)

			count, err := longCollection.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 1)
		})

		Convey("and an target of '-' restores truncated files from standard input", func() {
			longBsonFile, err := os.Open("testdata/longcollectionname/db1/" + longBsonName)
			So(err, ShouldBeNil)

			restore.ToolOptions.Collection = longCollectionName
			restore.ToolOptions.DB = "db1"
			restore.InputReader = longBsonFile
			restore.TargetDirectory = "-"
			result := restore.Restore()
			So(result.Err, ShouldBeNil)

			count, err := longCollection.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 1)
		})

		Convey("and specifying an nsExclude option", func() {
			restore.TargetDirectory = "testdata/longcollectionname"
			restore.NSOptions.NSExclude = make([]string, 1)
			restore.NSOptions.NSExclude[0] = "db1." + longCollectionName

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			So(result.Successes, ShouldEqual, 0)
			So(result.Failures, ShouldEqual, 0)

			count, err := longCollection.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 0)
		})

		Convey("and specifying an nsInclude option", func() {
			restore.TargetDirectory = "testdata/longcollectionname"
			restore.NSOptions.NSInclude = make([]string, 1)
			restore.NSOptions.NSInclude[0] = "db1." + longCollectionName

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			So(result.Successes, ShouldEqual, 1)
			So(result.Failures, ShouldEqual, 0)

			count, err := longCollection.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 1)
		})

		Convey("and specifying nsFrom and nsTo options", func() {
			restore.TargetDirectory = "testdata/longcollectionname"
			restore.NSOptions.NSFrom = make([]string, 1)
			restore.NSOptions.NSFrom[0] = "db1." + longCollectionName
			restore.NSOptions.NSTo = make([]string, 1)
			restore.NSOptions.NSTo[0] = "db1.aMuchShorterCollectionName"

			shortCollection := db.Collection("aMuchShorterCollectionName")
			err = shortCollection.Drop(t.Context())
			So(err, ShouldBeNil)

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			So(result.Successes, ShouldEqual, 1)
			So(result.Failures, ShouldEqual, 0)

			count, err := shortCollection.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 1)
		})
	})
}

func TestMongorestorePreserveUUID(t *testing.T) {
	testutil.SkipIfSharded(t, "it uses --preserveUUID, which mongos does not support")
	testutil.SkipForDisaggregatedStorage(
		t,
		"it restores with --preserveUUID, which mongorestore implements via applyOps, and DSC does not support that command",
	)
	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}
	fcv := testutil.GetFCV(session)
	if cmp, err := testutil.CompareFCV(fcv, "3.6"); err != nil || cmp < 0 {
		t.Skip("Requires server with FCV 3.6 or later")
	}

	// From mongorestore/testdata/oplogdump/db1/c1.metadata.json
	originalUUID := "699f503df64b4aa8a484a8052046fa3a"

	Convey("With a test MongoRestore", t, func() {
		c1 := session.Database("db1").Collection("c1")
		err = c1.Drop(t.Context())
		So(err, ShouldBeNil)

		Convey("normal restore gives new UUID", func() {
			args := []string{
				NumParallelCollectionsOption, "1",
				NumInsertionWorkersOption, "1",
				"testdata/oplogdump",
			}
			// --preserveUUID restores create collections through applyOps, which 4.2 rejects
			// from every role short of this user's anyAction-on-anyResource, so every
			// restore in this test runs as the oplogreplay user.
			restore, err := getRestore(t, testopts.OplogReplayAuth(), args...)
			So(err, ShouldBeNil)
			defer restore.Close()

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			count, err := c1.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 5)
			info, err := db.GetCollectionInfo(c1)
			So(err, ShouldBeNil)
			So(info.GetUUID(), ShouldNotEqual, originalUUID)
		})

		Convey("PreserveUUID restore without drop errors", func() {
			args := []string{
				NumParallelCollectionsOption, "1",
				NumInsertionWorkersOption, "1",
				PreserveUUIDOption,
				"testdata/oplogdump",
			}
			restore, err := getRestore(t, testopts.OplogReplayAuth(), args...)
			So(err, ShouldBeNil)
			defer restore.Close()

			result := restore.Restore()
			So(result.Err, ShouldNotBeNil)
			So(
				result.Err.Error(),
				ShouldContainSubstring,
				"cannot specify --preserveUUID without --drop",
			)
		})

		Convey("PreserveUUID with drop preserves UUID", func() {
			args := []string{
				NumParallelCollectionsOption, "1",
				NumInsertionWorkersOption, "1",
				PreserveUUIDOption,
				DropOption,
				"testdata/oplogdump",
			}
			restore, err := getRestore(t, testopts.OplogReplayAuth(), args...)
			So(err, ShouldBeNil)
			defer restore.Close()

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
			count, err := c1.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 5)
			info, err := db.GetCollectionInfo(c1)
			So(err, ShouldBeNil)
			So(info.GetUUID(), ShouldEqual, originalUUID)
		})

		Convey("PreserveUUID on a file without UUID metadata errors", func() {
			args := []string{
				NumParallelCollectionsOption, "1",
				NumInsertionWorkersOption, "1",
				PreserveUUIDOption,
				DropOption,
				"testdata/testdirs",
			}
			restore, err := getRestore(t, testopts.OplogReplayAuth(), args...)
			So(err, ShouldBeNil)
			defer restore.Close()

			result := restore.Restore()
			So(result.Err, ShouldBeNil)
		})

	})
}

// generateTestData creates the files used in TestMongorestoreMIOSOE.
func generateTestData() error {
	// If file exists already, don't both regenerating it.
	if _, err := os.Stat(mioSoeFile); err == nil {
		return nil
	}

	f, err := os.Create(mioSoeFile)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)

	// 10k unique _id's
	for i := 1; i < 10001; i++ {
		buf, err := bson.Marshal(bson.D{{"_id", i}})
		if err != nil {
			return err
		}
		_, err = w.Write(buf)
		if err != nil {
			return err
		}
	}

	// 1 duplicate _id
	buf, err := bson.Marshal(bson.D{{"_id", 5}})
	if err != nil {
		return err
	}
	_, err = w.Write(buf)
	if err != nil {
		return err
	}

	// 10k unique _id's
	for i := 10001; i < 20001; i++ {
		buf, err := bson.Marshal(bson.D{{"_id", i}})
		if err != nil {
			return err
		}
		_, err = w.Write(buf)
		if err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}

	return nil
}

// test --maintainInsertionOrder and --stopOnError behavior.
func TestMongorestoreMIOSOE(t *testing.T) {
	if err := generateTestData(); err != nil {
		t.Fatalf("Couldn't generate test data %v", err)
	}

	client, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}
	database := client.Database("miodb")
	coll := database.Collection("mio")

	Convey("default restore ignores dup key errors", t, func() {
		restore, err := getRestore(
			t,
			testopts.RestoreAuth(),
			mioSoeFile,
			CollectionOption,
			coll.Name(),
			DBOption,
			database.Name(),
			DropOption,
		)
		So(err, ShouldBeNil)
		defer restore.Close()
		So(restore.OutputOptions.MaintainInsertionOrder, ShouldBeFalse)

		result := restore.Restore()
		So(result.Err, ShouldBeNil)
		So(result.Successes, ShouldEqual, 20000)
		So(result.Failures, ShouldEqual, 1)

		count, err := coll.CountDocuments(t.Context(), bson.M{})
		So(err, ShouldBeNil)
		So(count, ShouldEqual, 20000)
	})

	Convey("--maintainInsertionOrder stops exactly on dup key errors", t, func() {
		restore, err := getRestore(
			t,
			testopts.RestoreAuth(),
			mioSoeFile,
			CollectionOption,
			coll.Name(),
			DBOption,
			database.Name(),
			DropOption,
			MaintainInsertionOrderOption,
		)
		So(err, ShouldBeNil)
		defer restore.Close()
		So(restore.OutputOptions.MaintainInsertionOrder, ShouldBeTrue)
		So(restore.OutputOptions.NumInsertionWorkers, ShouldEqual, 1)

		result := restore.Restore()
		So(result.Err, ShouldNotBeNil)
		So(result.Successes, ShouldEqual, 10000)
		So(result.Failures, ShouldEqual, 1)

		count, err := coll.CountDocuments(t.Context(), bson.M{})
		So(err, ShouldBeNil)
		So(count, ShouldEqual, 10000)
	})

	Convey("--stopOnError stops on dup key errors", t, func() {
		restore, err := getRestore(
			t,
			testopts.RestoreAuth(),
			mioSoeFile,
			CollectionOption,
			coll.Name(),
			DBOption,
			database.Name(),
			DropOption,
			StopOnErrorOption,
			NumParallelCollectionsOption,
			"1",
		)
		So(err, ShouldBeNil)
		defer restore.Close()
		So(restore.OutputOptions.StopOnError, ShouldBeTrue)

		result := restore.Restore()
		So(result.Err, ShouldNotBeNil)
		So(result.Successes, ShouldAlmostEqual, 10000, restore.OutputOptions.BulkBufferSize)
		So(result.Failures, ShouldEqual, 1)

		count, err := coll.CountDocuments(t.Context(), bson.M{})
		So(err, ShouldBeNil)
		So(count, ShouldAlmostEqual, 10000, restore.OutputOptions.BulkBufferSize)
	})

	err = database.Drop(t.Context())
	if err != nil {
		t.Fatalf("Could not drop database")
	}
}

func TestDeprecatedIndexOptions(t *testing.T) {
	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}

	Convey("With a test MongoRestore", t, func() {
		args := []string{
			NumParallelCollectionsOption, "1",
			NumInsertionWorkersOption, "1",
		}

		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		db := session.Database("indextest")

		coll := db.Collection("test_collection")
		err = coll.Drop(t.Context())
		So(err, ShouldBeNil)
		defer func() {
			dropErr := coll.Drop(t.Context())
			So(dropErr, ShouldBeNil)
		}()
		Convey("Creating index with invalid option should throw error", func() {
			restore.TargetDirectory = "testdata/indextestdump"
			result := restore.Restore()
			So(result.Err, ShouldNotBeNil)
			So(
				result.Err.Error(),
				ShouldStartWith,
				`indextest.test_collection: error creating indexes for indextest.test_collection: createIndex error:`,
			)

			So(result.Successes, ShouldEqual, 100)
			So(result.Failures, ShouldEqual, 0)
			count, err := coll.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 100)
		})

		err = coll.Drop(t.Context())
		So(err, ShouldBeNil)

		args = []string{
			NumParallelCollectionsOption, "1",
			NumInsertionWorkersOption, "1",
			ConvertLegacyIndexesOption,
		}

		restore, err = getRestore(t, testopts.RestoreAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		Convey(
			"Creating index with invalid option and --convertLegacyIndexes should succeed",
			func() {
				restore.TargetDirectory = "testdata/indextestdump"
				result := restore.Restore()
				So(result.Err, ShouldBeNil)

				So(result.Successes, ShouldEqual, 100)
				So(result.Failures, ShouldEqual, 0)
				count, err := coll.CountDocuments(t.Context(), bson.M{})
				So(err, ShouldBeNil)
				So(count, ShouldEqual, 100)
			},
		)
	})
}

// TestFixDuplicatedLegacyIndexes restores a metadata file defining {foo: ""}, {foo: 1.0}, {foo: 1},
// and {foo: 2} with --convertLegacyIndexes. Under pre-3.4 index key semantics the first three all
// mean {foo: 1}, so after conversion only one of them should be created, alongside {foo: 2}.
func TestFixDuplicatedLegacyIndexes(t *testing.T) {
	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}

	restore, err := getRestore(t, testopts.RestoreAuth(), ConvertLegacyIndexesOption)
	require.NoError(t, err)
	defer restore.Close()

	testDB := session.Database("indextest")
	defer func() {
		require.NoError(t, testDB.Drop(t.Context()))
	}()

	restore.TargetDirectory = "testdata/duplicate_index_key"
	result := restore.Restore()
	require.NoError(t, result.Err)
	assert.Zero(t, result.Successes, "the dump contains no documents")
	assert.Zero(t, result.Failures, "no documents should fail to restore")

	indexCursor, err := testDB.Collection("duplicate_index_key").Indexes().List(t.Context())
	require.NoError(t, err)

	var indexResults []struct {
		Name string `bson:"name"`
		Key  bson.D `bson:"key"`
	}
	require.NoError(t, indexCursor.All(t.Context(), &indexResults))

	indexKeys := make(map[string]bson.D)
	for _, res := range indexResults {
		indexKeys[res.Name] = res.Key
	}

	// The _id index, the {foo: 2} index, and exactly one spelling of {foo: 1}. Which spelling
	// survives the dedup depends on the order the index catalog hands mongorestore, which comes
	// from a map iteration and varies between runs.
	require.Len(
		t,
		indexKeys,
		3,
		"the _id index, one {foo: 1} index, and the {foo: 2} index should have been created",
	)

	var keptFoo1 []string
	for _, name := range []string{"foo_", "foo_1", "foo_1.0"} {
		if _, ok := indexKeys[name]; ok {
			keptFoo1 = append(keptFoo1, name)
		}
	}
	require.Len(
		t,
		keptFoo1,
		1,
		"exactly one of foo_, foo_1, or foo_1.0 should have been created",
	)
	assert.True(
		t,
		bsonutil.IsIndexKeysEqual(indexKeys[keptFoo1[0]], bson.D{{"foo", int32(1)}}),
		"the kept %s index should have key {foo: 1}, got %v", keptFoo1[0], indexKeys[keptFoo1[0]],
	)
	assert.True(
		t,
		bsonutil.IsIndexKeysEqual(indexKeys["foo_2"], bson.D{{"foo", int32(2)}}),
		"the {foo: 2} index should have key {foo: 2}, got %v", indexKeys["foo_2"],
	)
}

// TestConvertLegacyIndexesSameKeyDifferentOptions restores a generated dump whose metadata
// defines {foo: ""} with unique: true and {foo: 1} without unique with --convertLegacyIndexes.
// After legacy key conversion both indexes have the key {foo: 1}, but their specs differ in the
// unique option, and a server with FCV 5.0+ creates both. Skipping an index because its converted
// key pattern matches an already-kept index, without comparing options, can silently drop a
// unique constraint (TOOLS-4503).
func TestConvertLegacyIndexesSameKeyDifferentOptions(t *testing.T) {
	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}

	// Same-key indexes that differ only in the unique option require a server with FCV 5.0+,
	// which added unique and sparse to the index signature (SERVER-47657). Older servers reject
	// those pairs, so convertLegacyIndexes keeps skipping same-key indexes there; this test
	// only applies where the server can create both.
	fcv := testutil.GetFCV(session)
	if cmp, err := testutil.CompareFCV(fcv, "5.0"); err != nil || cmp < 0 {
		t.Skip("Requires server with FCV 5.0 or later")
	}

	const ns = "indextest.same_key_different_options"

	// The metadata mimics a dump of an index create with a pre-3.4 Server version. `{foo: ""}` is a
	// legacy spelling of `{foo: 1}`, and the two same-key indexes differ only in the `unique`
	// option.
	dumpDir := testDumpDir{
		dirName: "same_key_different_options",
		collections: []testCollData{{
			ns: ns,
			metadata: bson.D{
				{Key: "options", Value: bson.D{}},
				{Key: "indexes", Value: bson.A{
					bson.D{
						{Key: "v", Value: int32(1)},
						{Key: "key", Value: bson.D{{Key: "_id", Value: int32(1)}}},
						{Key: "name", Value: "_id_"},
						{Key: "ns", Value: ns},
					},
					bson.D{
						{Key: "v", Value: int32(1)},
						{Key: "key", Value: bson.D{{Key: "foo", Value: ""}}},
						{Key: "name", Value: "foo_unique"},
						{Key: "unique", Value: true},
						{Key: "ns", Value: ns},
					},
					bson.D{
						{Key: "v", Value: int32(1)},
						{Key: "key", Value: bson.D{{Key: "foo", Value: int32(1)}}},
						{Key: "name", Value: "foo_1"},
						{Key: "ns", Value: ns},
					},
				}},
			},
		}},
	}

	require.NoError(t, dumpDir.Create(), "building the dump directory")
	t.Cleanup(func() {
		require.NoError(t, dumpDir.Cleanup(), "removing the generated dump directory")
	})

	restore, err := getRestore(t, testopts.RestoreAuth(), ConvertLegacyIndexesOption)
	require.NoError(t, err)
	defer restore.Close()

	testDB := session.Database("indextest")
	defer func() {
		require.NoError(t, testDB.Drop(t.Context()))
	}()

	restore.TargetDirectory = dumpDir.Path()
	result := restore.Restore()
	require.NoError(t, result.Err)
	assert.Zero(t, result.Successes, "the dump contains no documents")
	assert.Zero(t, result.Failures, "no documents should fail to restore")

	indexCursor, err := testDB.Collection("same_key_different_options").Indexes().List(t.Context())
	require.NoError(t, err)

	type indexSpec struct {
		Name   string `bson:"name"`
		Key    bson.D `bson:"key"`
		Unique bool   `bson:"unique"`
	}

	var indexResults []indexSpec
	require.NoError(t, indexCursor.All(t.Context(), &indexResults))

	indexesByName := make(map[string]indexSpec)
	for _, index := range indexResults {
		indexesByName[index.Name] = index
	}

	// Both same-key indexes must be kept no matter which one the index catalog hands to
	// mongorestore first, so the test asserts on both indexes by name rather than counting
	// indexes with the key {foo: 1}.
	require.Len(
		t,
		indexesByName,
		3,
		"the _id index and both {foo: 1} indexes (unique and non-unique) should have been created",
	)

	assert.True(
		t,
		bsonutil.IsIndexKeysEqual(indexesByName["foo_unique"].Key, bson.D{{"foo", int32(1)}}),
		"the unique index should have the key {foo: 1} after legacy key conversion, got %v",
		indexesByName["foo_unique"].Key,
	)
	assert.True(
		t,
		indexesByName["foo_unique"].Unique,
		"the index dumped as {foo: \"\"} with unique: true should be created as a unique index",
	)

	assert.True(
		t,
		bsonutil.IsIndexKeysEqual(indexesByName["foo_1"].Key, bson.D{{"foo", int32(1)}}),
		"the non-unique index should have the key {foo: 1}, got %v",
		indexesByName["foo_1"].Key,
	)
	assert.False(
		t,
		indexesByName["foo_1"].Unique,
		"the index dumped as {foo: 1} without unique should be created as a non-unique index",
	)
}

func TestDeprecatedIndexOptionsOn44FCV(t *testing.T) {
	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}
	fcv := testutil.GetFCV(session)
	if cmp, err := testutil.CompareFCV(fcv, "4.4"); err != nil || cmp < 0 {
		t.Skip("Requires server with FCV 4.4 or later")
	}

	Convey("With a test MongoRestore", t, func() {
		args := []string{
			NumParallelCollectionsOption, "1",
			NumInsertionWorkersOption, "1",
		}

		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		// The setup and assertions below run as the harness session, not the restore's: the
		// restore user cannot aggregate, and a count is an aggregate.
		db := session.Database("indextest")

		// 4.4 removes the 'ns' field nested under the 'index' field in metadata.json
		coll := db.Collection("test_coll_no_index_ns")
		err = coll.Drop(t.Context())
		So(err, ShouldBeNil)
		defer func() {
			dropErr := coll.Drop(t.Context())
			So(dropErr, ShouldBeNil)
		}()

		Convey("Creating index with 4.4 FCV should succeed", func() {
			restore.TargetDirectory = "testdata/indexmetadata"
			result := restore.Restore()
			So(result.Err, ShouldBeNil)

			So(result.Successes, ShouldEqual, 100)
			So(result.Failures, ShouldEqual, 0)
			count, err := coll.CountDocuments(t.Context(), bson.M{})
			So(err, ShouldBeNil)
			So(count, ShouldEqual, 100)
		})
	})
}

func TestLongIndexName(t *testing.T) {
	Convey("With a test MongoRestore", t, func() {
		args := []string{
			NumParallelCollectionsOption, "1",
			NumInsertionWorkersOption, "1",
		}

		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		// The setup and assertions below run as the harness session, not the restore's: the
		// restore user cannot list indexes.
		session, err := testutil.GetBareSession(t)
		So(err, ShouldBeNil)

		coll := session.Database("longindextest").Collection("test_collection")
		err = coll.Drop(t.Context())
		So(err, ShouldBeNil)
		defer func() {
			dropErr := coll.Drop(t.Context())
			So(dropErr, ShouldBeNil)
		}()

		Convey(
			"Creating index with a full name longer than 127 bytes should succeed",
			func() {
				restore.TargetDirectory = "testdata/longindextestdump"
				result := restore.Restore()
				So(result.Err, ShouldBeNil)

				indexes := session.Database("longindextest").
					Collection("test_collection").
					Indexes()
				c, err := indexes.List(t.Context())
				So(err, ShouldBeNil)

				type indexRes struct {
					Name string
				}
				var names []string
				for c.Next(t.Context()) {
					var r indexRes
					err := c.Decode(&r)
					So(err, ShouldBeNil)
					names = append(names, r.Name)
				}
				So(len(names), ShouldEqual, 2)
				sort.Strings(names)
				So(names[0], ShouldEqual, "_id_")
				So(
					names[1],
					ShouldEqual,
					"a_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
				)
			},
		)

	})
}

func TestKnownCollections(t *testing.T) {
	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}

	Convey("With a test MongoRestore", t, func() {
		args := []string{
			NumParallelCollectionsOption, "1",
			NumInsertionWorkersOption, "1",
		}

		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		session, _ = restore.SessionProvider.GetSession()
		db := session.Database("test")
		defer func() {
			dropErr := db.Collection("foo").Drop(t.Context())
			So(dropErr, ShouldBeNil)
		}()

		Convey(
			"Once collection foo has been restored, it should exist in restore.knownCollections",
			func() {
				restore.TargetDirectory = "testdata/foodump"
				result := restore.Restore()
				So(result.Err, ShouldBeNil)

				var namespaceExistsInCache bool
				if cols, ok := restore.knownCollections["test"]; ok {
					for _, collName := range cols {
						if collName == "foo" {
							namespaceExistsInCache = true
						}
					}
				}
				So(namespaceExistsInCache, ShouldBeTrue)
			},
		)
	})
}

func TestReadPreludeMetadata(t *testing.T) {
	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}

	Convey("With a test MongoRestore", t, func() {
		args := []string{
			NumParallelCollectionsOption, "1",
			NumInsertionWorkersOption, "1",
		}

		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		session, _ = restore.SessionProvider.GetSession()
		database := session.Database("test")
		defer func() {
			dropErr := database.Collection("foo").Drop(t.Context())
			So(dropErr, ShouldBeNil)
		}()

		Convey("sets serverDumpVersion from prelude.json when dump dir is target", func() {
			restore.TargetDirectory = "testdata/prelude_test/prelude_top_level"
			result := restore.Restore()
			So(result.Err, ShouldBeNil)

			So(restore.dumpServerVersion, ShouldEqual, db.Version{7, 0, 16})
		})

		Convey("sets serverDumpVersion from prelude.json.gz when gzipped dump is used", func() {
			restore.TargetDirectory = "testdata/prelude_test/prelude_gzip/test"
			restore.InputOptions.Gzip = true
			result := restore.Restore()
			So(result.Err, ShouldBeNil)

			So(restore.dumpServerVersion, ShouldEqual, db.Version{7, 0, 16})
		})

		Convey(
			"sets serverDumpVersion from prelude.json in main dump dir when db dir is target",
			func() {
				restore.TargetDirectory = "testdata/prelude_test/prelude_top_level/test"
				result := restore.Restore()
				So(result.Err, ShouldBeNil)

				So(restore.dumpServerVersion, ShouldEqual, db.Version{7, 0, 16})
			},
		)

		Convey(
			"sets serverDumpVersion from prelude.json from the db's directory",
			func() {
				restore.TargetDirectory = "testdata/prelude_test/prelude_db_target/test"
				restore.ToolOptions.DB = "test"
				result := restore.Restore()
				So(result.Err, ShouldBeNil)

				So(restore.dumpServerVersion, ShouldEqual, db.Version{7, 0, 16})
			},
		)

		Convey(
			"sets serverDumpVersion from prelude.json in parent directory when file is used as target",
			func() {
				restore.TargetDirectory = "testdata/prelude_test/prelude_top_level/test/foo.bson"
				result := restore.Restore()
				So(result.Err, ShouldBeNil)

				So(restore.dumpServerVersion, ShouldEqual, db.Version{7, 0, 16})
			},
		)

		Convey(
			"does not error out when server version is unknown",
			func() {
				restore.TargetDirectory = "testdata/prelude_test/server_version_unknown"
				result := restore.Restore()
				So(result.Err, ShouldBeNil)

				So(restore.dumpServerVersion, ShouldEqual, db.Version{})
			},
		)

		Convey(
			"does not error out when prelude is not available",
			func() {
				restore.TargetDirectory = "testdata/foodump"
				result := restore.Restore()
				So(result.Err, ShouldBeNil)

				So(restore.dumpServerVersion, ShouldEqual, db.Version{})
			},
		)
	})
}

func TestHashedIndexes(t *testing.T) {
	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}

	type indexRes struct {
		Key bson.D
	}

	Convey("Test MongoRestore with hashed indexes", t, func() {
		args := []string{}

		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		db := session.Database("testdata")

		defer func() {
			dropErr := db.Collection("hashedIndexes").Drop(t.Context())
			So(dropErr, ShouldBeNil)
		}()

		Convey("All indexes should be unchanged", func() {
			restore.TargetDirectory = "testdata/hashedIndexes.bson"
			result := restore.Restore()
			So(result.Err, ShouldBeNil)

			indexes := db.Collection("hashedIndexes").Indexes()
			c, err := indexes.List(t.Context())
			So(err, ShouldBeNil)
			var res indexRes

			for c.Next(t.Context()) {
				err := c.Decode(&res)
				So(err, ShouldBeNil)
				for _, key := range res.Key {
					if key.Key == "b" {
						So(key.Value, ShouldEqual, "hashed")
					} else if key.Key == "a.a" {
						So(key.Value, ShouldEqual, 1)
					} else if key.Key == "a.b" {
						So(key.Value, ShouldEqual, "hashed")
					} else if key.Key != "_id" {
						t.Fatalf("Unexpected Index: %v", key.Key)
					}
				}
			}
		})
	})
}

func TestAutoIndexIdLocalDB(t *testing.T) {
	testutil.SkipIfSharded(t, "it writes to the local database, which mongos does not allow")
	ctx := t.Context()

	sessionProvider, _, err := testutil.GetBareSessionProvider(t)
	if err != nil {
		t.Fatalf("No cluster available: %v", err)
	}

	serverVersion, err := sessionProvider.ServerVersionArray()
	if err != nil {
		t.Fatalf("Could not get Server version: %v", err)
	}
	if serverVersion.GTE(db.Version{8, 2, 0}) {
		t.Skipf(
			"createCollection no longer accepts autoIndexID as of Server version 8.2.0; testing with %s",
			serverVersion.String(),
		)
	}

	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}

	Convey(
		"Test MongoRestore with {autoIndexId: false} in a local database's collection",
		t,
		func() {
			dbName := session.Database("local")

			// Drop the collection to clean up resources
			//
			//nolint:errcheck
			defer dbName.Collection("test_auto_idx").Drop(ctx)

			testutil.EnsureRestoreUser(t)
			opts, err := ParseOptions(
				testopts.ToolCLIArgs(
					os.Getenv(testopts.URIEnvVar),
					testopts.RestoreAuth(),
				),
				"", "",
			)
			So(err, ShouldBeNil)

			// Set retryWrites to false since it is unsupported on `local` db.
			retryWrites := false
			opts.RetryWrites = &retryWrites

			restore, err := New(opts)
			So(err, ShouldBeNil)

			restore.TargetDirectory = "testdata/local/test_auto_idx.bson"
			result := restore.Restore()
			So(result.Err, ShouldBeNil)

			// Find the collection
			filter := bson.D{{"name", "test_auto_idx"}}
			cursor, err := session.Database("local").ListCollections(ctx, filter)
			So(err, ShouldBeNil)

			defer cursor.Close(ctx)

			documentExists := cursor.Next(ctx)
			So(documentExists, ShouldBeTrue)

			var collInfo struct {
				Options bson.M
			}
			err = cursor.Decode(&collInfo)
			So(err, ShouldBeNil)

			So(collInfo.Options["autoIndexId"], ShouldBeFalse)
		},
	)
}

func TestAutoIndexIdNonLocalDB(t *testing.T) {
	ctx := t.Context()

	sessionProvider, _, err := testutil.GetBareSessionProvider(t)
	if err != nil {
		t.Fatalf("No cluster available: %v", err)
	}

	serverVersion, err := sessionProvider.ServerVersionArray()
	if err != nil {
		t.Fatalf("Could not get Server version: %v", err)
	}
	if serverVersion.GTE(db.Version{8, 2, 0}) {
		t.Skipf(
			"createCollection no longer accepts autoIndexID as of Server version 8.2.0; testing with %s",
			serverVersion.String(),
		)
	}

	session, err := testutil.GetBareSession(t)
	if err != nil {
		t.Fatalf("No server available")
	}

	Convey(
		"Test MongoRestore with {autoIndexId: false} in a non-local database's collection",
		t,
		func() {
			Convey("Do not set --preserveUUID\n", func() {
				dbName := session.Database("testdata")

				// Drop the collection to clean up resources
				//
				//nolint:errcheck
				defer dbName.Collection("test_auto_idx").Drop(ctx)

				var args []string

				restore, err := getRestore(t, testopts.RestoreAuth(), args...)
				So(err, ShouldBeNil)
				defer restore.Close()

				restore.TargetDirectory = "testdata/test_auto_idx.bson"
				result := restore.Restore()
				So(result.Err, ShouldBeNil)

				// Find the collection
				filter := bson.D{{"name", "test_auto_idx"}}
				cursor, err := session.Database("testdata").ListCollections(ctx, filter)
				So(err, ShouldBeNil)

				defer cursor.Close(ctx)

				documentExists := cursor.Next(ctx)
				So(documentExists, ShouldBeTrue)

				var collInfo struct {
					Options bson.M
				}
				err = cursor.Decode(&collInfo)
				So(err, ShouldBeNil)

				Convey(
					"{autoIndexId: false} should be flipped to true if server version >= 4.0",
					func() {
						if restore.serverVersion.GTE(db.Version{4, 0, 0}) {
							So(collInfo.Options["autoIndexId"], ShouldBeTrue)
						} else {
							So(collInfo.Options["autoIndexId"], ShouldBeFalse)
						}
					},
				)
			})
			dbName := session.Database("testdata")

			// Drop the collection to clean up resources
			//
			//nolint:errcheck
			defer dbName.Collection("test_auto_idx").Drop(ctx)

			// The --preserveUUID restore creates the collection through applyOps, which
			// 4.2 rejects from every role short of the oplogreplay user's
			// anyAction-on-anyResource.
			args := []string{
				PreserveUUIDOption, "1",
				DropOption,
			}

			restore, err := getRestore(t, testopts.OplogReplayAuth(), args...)
			So(err, ShouldBeNil)
			defer restore.Close()

			isSharded, err := sessionProvider.IsMongos()
			So(err, ShouldBeNil)

			// mongos does not support --preserveUUID, so only exercise it on topologies that do.
			if restore.serverVersion.GTE(db.Version{4, 0, 0}) && !isSharded {
				Convey("Set --preserveUUID if server version >= 4.0\n", func() {
					restore.TargetDirectory = "testdata/test_auto_idx.bson"
					result := restore.Restore()
					So(result.Err, ShouldBeNil)

					// Find the collection
					filter := bson.D{{"name", "test_auto_idx"}}
					cursor, err := session.Database("testdata").ListCollections(ctx, filter)
					So(err, ShouldBeNil)

					defer cursor.Close(ctx)

					documentExists := cursor.Next(ctx)
					So(documentExists, ShouldBeTrue)

					var collInfo struct {
						Options bson.M
					}
					err = cursor.Decode(&collInfo)
					So(err, ShouldBeNil)

					Convey(
						"{autoIndexId: false} should be flipped to true if server version >= 4.0",
						func() {
							if restore.serverVersion.GTE(db.Version{4, 0, 0}) {
								So(collInfo.Options["autoIndexId"], ShouldBeTrue)
							} else {
								So(collInfo.Options["autoIndexId"], ShouldBeFalse)
							}
						},
					)
				})
			}
		},
	)
}

// TestSkipSystemCollections asserts that certain system collections like "config.systems.sessions" and the transaction
// related tables aren't applied via applyops when replaying the oplog.
func TestSkipSystemCollections(t *testing.T) {
	testutil.SkipForDisaggregatedStorage(
		t,
		"it replays an oplog, and DSC does not support the applyOps command",
	)
	ctx := t.Context()

	sessionProvider, _, err := testutil.GetBareSessionProvider(t)
	if err != nil {
		t.Fatalf("No cluster available: %v", err)
	}
	defer sessionProvider.Close()

	session, err := sessionProvider.GetSession()
	if err != nil {
		t.Fatalf("No client available")
	}

	if ok, _ := sessionProvider.IsReplicaSet(); !ok {
		t.SkipNow()
	}

	_, err = sessionProvider.GetNodeType()
	if err != nil {
		t.Fatalf("Could not get node type")
	}

	Convey("With a test MongoRestore instance", t, func() {
		db3 := session.Database("db3")

		// Drop the collection to clean up resources
		//
		//nolint:errcheck
		defer db3.Collection("c1").Drop(ctx)

		args := []string{
			DirectoryOption, "testdata/oplog_partial_skips",
			OplogReplayOption,
			DropOption,
		}

		currentTS := uint32(time.Now().UTC().Unix())

		restore, err := getRestore(t, testopts.OplogReplayAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		// Run mongorestore
		result := restore.Restore()
		So(result.Err, ShouldBeNil)

		Convey(
			"applyOps should skip certain system-related collections during mongorestore",
			func() {
				queryObj := bson.D{
					{"$and",
						bson.A{
							bson.D{{"ts", bson.M{"$gte": bson.Timestamp{T: currentTS, I: 1}}}},
							bson.D{{"$or", bson.A{
								bson.D{
									{"ns", bson.Regex{Pattern: "^config.system.sessions*"}},
								},
								bson.D{{"ns", bson.Regex{Pattern: "^config.cache.*"}}},
							}}},
						},
					},
				}

				cursor, err := session.Database("local").
					Collection("oplog.rs").
					Find(t.Context(), queryObj, nil)
				So(err, ShouldBeNil)

				flag := cursor.Next(ctx)
				So(flag, ShouldBeFalse)

				cursor.Close(ctx)
			},
		)
	})
}

// TestSkipStartAndAbortIndexBuild asserts that all "startIndexBuild" and "abortIndexBuild" oplog
// entries are skipped when restoring the oplog.
func TestSkipStartAndAbortIndexBuild(t *testing.T) {
	testutil.SkipForDisaggregatedStorage(
		t,
		"it replays an oplog, and DSC does not support the applyOps command",
	)
	ctx := t.Context()

	sessionProvider, _, err := testutil.GetBareSessionProvider(t)
	if err != nil {
		t.Fatalf("No cluster available: %v", err)
	}
	defer sessionProvider.Close()

	session, err := sessionProvider.GetSession()
	if err != nil {
		t.Fatalf("No client available")
	}

	if ok, _ := sessionProvider.IsReplicaSet(); !ok {
		t.SkipNow()
	}

	Convey("With a test MongoRestore instance", t, func() {
		testdb := session.Database("test")

		// Drop the collection to clean up resources
		//
		//nolint:errcheck
		defer testdb.Collection("skip_index_entries").Drop(ctx)

		// oplog.bson only has startIndexBuild and abortIndexBuild entries
		args := []string{
			DirectoryOption, "testdata/oplog_ignore_index",
			OplogReplayOption,
			DropOption,
		}

		restore, err := getRestore(t, testopts.OplogReplayAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		if restore.serverVersion.GTE(db.Version{4, 4, 0}) {
			// Run mongorestore
			dbLocal := session.Database("local")
			queryObj := bson.D{{
				"and", bson.A{
					bson.D{{"ns", bson.M{"$ne": "config.system.sessions"}}},
					bson.D{{"op", bson.M{"$ne": "n"}}},
				},
			}}

			countBeforeRestore, err := dbLocal.Collection("oplog.rs").CountDocuments(ctx, queryObj)
			So(err, ShouldBeNil)

			result := restore.Restore()
			So(result.Err, ShouldBeNil)

			Convey("No new oplog entries should be recorded", func() {
				// Filter out no-ops
				countAfterRestore, err := dbLocal.Collection("oplog.rs").
					CountDocuments(ctx, queryObj)

				So(err, ShouldBeNil)
				So(countBeforeRestore, ShouldEqual, countAfterRestore)
			})
		}
	})
}

// TestcommitIndexBuild asserts that all "commitIndexBuild" are converted to creatIndexes commands.
func TestCommitIndexBuild(t *testing.T) {
	testutil.SkipIfSharded(t, "it replays an oplog, and mongos does not support applyOps")
	testutil.SkipForDisaggregatedStorage(
		t,
		"it replays an oplog, and DSC does not support the applyOps command",
	)
	ctx := t.Context()
	testDB := "commit_index"

	sessionProvider, _, err := testutil.GetBareSessionProvider(t)
	if err != nil {
		t.Fatalf("No cluster available: %v", err)
	}
	defer sessionProvider.Close()

	session, err := sessionProvider.GetSession()
	if err != nil {
		t.Fatalf("No client available")
	}

	fcv := testutil.GetFCV(session)
	if cmp, err := testutil.CompareFCV(fcv, "4.4"); err != nil || cmp < 0 {
		t.Skip("Requires server with FCV at least 4.4")
	}

	_, err = sessionProvider.GetNodeType()
	if err != nil {
		t.Fatalf("Could not get node type")
	}

	Convey("With a test MongoRestore instance", t, func() {
		testdb := session.Database(testDB)

		// Drop the collection to clean up resources
		//
		//nolint:errcheck
		defer testdb.Collection(testDB).Drop(ctx)

		args := []string{
			DirectoryOption, "testdata/commit_indexes_build",
			OplogReplayOption,
			DropOption,
		}

		restore, err := getRestore(t, testopts.OplogReplayAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		// Run mongorestore
		result := restore.Restore()
		So(result.Err, ShouldBeNil)

		Convey(
			"RestoreOplog() should convert commitIndexBuild op to createIndexes cmd and build index",
			func() {
				destColl := session.Database("commit_index").Collection("test")
				indexes, _ := destColl.Indexes().List(t.Context())

				type indexSpec struct {
					Name, NS                string
					Key                     bson.D
					Unique                  bool    `bson:",omitempty"`
					DropDups                bool    `bson:"dropDups,omitempty"`
					Background              bool    `bson:",omitempty"`
					Sparse                  bool    `bson:",omitempty"`
					Bits                    int     `bson:",omitempty"`
					Min                     float64 `bson:",omitempty"`
					Max                     float64 `bson:",omitempty"`
					BucketSize              float64 `bson:"bucketSize,omitempty"`
					ExpireAfter             int     `bson:"expireAfterSeconds,omitempty"`
					Weights                 bson.D  `bson:",omitempty"`
					DefaultLanguage         string  `bson:"default_language,omitempty"`
					LanguageOverride        string  `bson:"language_override,omitempty"`
					TextIndexVersion        int     `bson:"textIndexVersion,omitempty"`
					PartialFilterExpression bson.M  `bson:"partialFilterExpression,omitempty"`

					Collation bson.D `bson:"collation,omitempty"`
				}

				indexCnt := 0
				for indexes.Next(t.Context()) {
					var index indexSpec
					err := indexes.Decode(&index)
					So(err, ShouldBeNil)
					indexCnt++
				}
				// Should create 3 indexes: _id and two others
				So(indexCnt, ShouldEqual, 3)
			},
		)
	})
}

// CreateIndexes oplog will be applied directly for versions < 4.4 and converted to createIndex cmd > 4.4.
func TestCreateIndexes(t *testing.T) {
	testutil.SkipIfSharded(t, "it replays an oplog, and mongos does not support applyOps")
	testutil.SkipForDisaggregatedStorage(
		t,
		"it replays an oplog, and DSC does not support the applyOps command",
	)
	ctx := t.Context()
	testDB := "create_indexes"

	sessionProvider, _, err := testutil.GetBareSessionProvider(t)
	if err != nil {
		t.Fatalf("No cluster available: %v", err)
	}
	defer sessionProvider.Close()

	session, err := sessionProvider.GetSession()
	if err != nil {
		t.Fatalf("No client available")
	}

	_, err = sessionProvider.GetNodeType()
	if err != nil {
		t.Fatalf("Could not get node type")
	}

	Convey("With a test MongoRestore instance", t, func() {
		testdb := session.Database(testDB)

		// Drop the collection to clean up resources
		//
		//nolint:errcheck
		defer testdb.Collection(testDB).Drop(ctx)

		args := []string{
			DirectoryOption, "testdata/create_indexes",
			OplogReplayOption,
			DropOption,
		}

		restore, err := getRestore(t, testopts.OplogReplayAuth(), args...)
		So(err, ShouldBeNil)

		defer restore.Close()

		// Run mongorestore
		result := restore.Restore()
		So(result.Err, ShouldBeNil)

		Convey(
			"RestoreOplog() should convert commitIndexBuild op to createIndexes cmd and build index",
			func() {
				destColl := session.Database("create_indexes").Collection("test")
				indexes, _ := destColl.Indexes().List(t.Context())

				type indexSpec struct {
					Name, NS                string
					Key                     bson.D
					Unique                  bool    `bson:",omitempty"`
					DropDups                bool    `bson:"dropDups,omitempty"`
					Background              bool    `bson:",omitempty"`
					Sparse                  bool    `bson:",omitempty"`
					Bits                    int     `bson:",omitempty"`
					Min                     float64 `bson:",omitempty"`
					Max                     float64 `bson:",omitempty"`
					BucketSize              float64 `bson:"bucketSize,omitempty"`
					ExpireAfter             int     `bson:"expireAfterSeconds,omitempty"`
					Weights                 bson.D  `bson:",omitempty"`
					DefaultLanguage         string  `bson:"default_language,omitempty"`
					LanguageOverride        string  `bson:"language_override,omitempty"`
					TextIndexVersion        int     `bson:"textIndexVersion,omitempty"`
					PartialFilterExpression bson.M  `bson:"partialFilterExpression,omitempty"`

					Collation bson.D `bson:"collation,omitempty"`
				}

				indexCnt := 0
				for indexes.Next(t.Context()) {
					var index indexSpec
					err := indexes.Decode(&index)
					So(err, ShouldBeNil)
					indexCnt++
				}
				// Should create 3 indexes: _id and two others
				So(indexCnt, ShouldEqual, 3)
			},
		)
	})
}

func TestGeoHaystackIndexes(t *testing.T) {
	ctx := t.Context()
	dbName := "geohaystack_test"

	sessionProvider, _, err := testutil.GetBareSessionProvider(t)
	if err != nil {
		t.Fatalf("No cluster available: %v", err)
	}

	defer sessionProvider.Close()

	session, err := sessionProvider.GetSession()
	if err != nil {
		t.Fatalf("No client available")
	}

	fcv := testutil.GetFCV(session)
	if cmp, err := testutil.CompareFCV(fcv, "5.0"); err != nil || cmp < 0 {
		t.Skip("Requires server with FCV 5.0 or later")
	}

	Convey("With a test MongoRestore instance", t, func() {
		testdb := session.Database(dbName)

		// Drop the collection to clean up resources
		//
		//nolint:errcheck
		defer testdb.Collection("foo").Drop(ctx)

		args := []string{
			DirectoryOption, "testdata/coll_with_geohaystack_index",
			DropOption,
		}

		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		So(err, ShouldBeNil)
		defer restore.Close()

		// Run mongorestore
		result := restore.Restore()
		So(result.Err, ShouldNotBeNil)

		So(result.Err.Error(), ShouldContainSubstring, "found a geoHaystack index")
	})
}

// ----------------------------------------------------------------------
// All tests from this point onwards use testify, not convey. See the
// CONTRIBUTING.md file in the top level of the repo for details on how to
// write tests using testify.
// ----------------------------------------------------------------------

// timeseriesRestoreTest contains the shared state for timeseries restore subtests: the session the
// helpers use, the one database every subtest restores into and drops between runs, and the server
// version the assertions branch on.
type timeseriesRestoreTest struct {
	session       *mongo.Client
	serverVersion db.Version
	dbName        string
	testdb        *mongo.Database
	dataColl      *mongo.Collection
	bucketsColl   *mongo.Collection
}

// TestRestoreTimeseriesCollections restores dumps the test itself produces: it seeds a
// timeseries collection on the test cluster, dumps it with the current mongodump against
// the current server - the only dump and restore pairing we support - and restores that.
// The restores run as the default restore user, because nothing they do exceeds the
// restore role: the bucket writes fall under its any_system_buckets grants on viewful
// servers and performRawDataOperations on viewless ones.
func TestRestoreTimeseriesCollections(t *testing.T) {
	dbName := "timeseries_test"

	sessionProvider, _, err := testutil.GetBareSessionProvider(t)
	require.NoError(t, err, "no cluster available")

	defer sessionProvider.Close()

	session, err := sessionProvider.GetSession()
	require.NoError(t, err, "no client available")

	fcv := testutil.GetFCV(session)
	if cmp, err := testutil.CompareFCV(fcv, "5.0"); err != nil || cmp < 0 {
		t.Skip("Requires server with FCV 5.0 or later")
	}

	serverVersion, err := sessionProvider.ServerVersionArray()
	require.NoError(t, err, "can get server version")

	testdb := session.Database(dbName)
	tt := &timeseriesRestoreTest{
		session:       session,
		serverVersion: serverVersion,
		dbName:        dbName,
		testdb:        testdb,
		dataColl:      testdb.Collection(timeseriesTestColl),
		bucketsColl:   testdb.Collection(common.TimeseriesBucketPrefix + timeseriesTestColl),
	}
	tt.dropTestDB(t)

	t.Run("normal restore", tt.testNormalRestore)
	t.Run("failure cases", tt.testFailureCases)
	t.Run("oplogReplay", tt.testOplogReplay)
	t.Run("existing coll with --drop", tt.testExistingCollWithDrop)
	t.Run("--noOptionsRestore", tt.testNoOptionsRestore)
	t.Run("invalid system.buckets", tt.testInvalidBuckets)
	t.Run("invalid system.buckets with bypassDocumentValidation", tt.testInvalidBucketsWithBypass)
	t.Run("system.buckets BSON with metadata", tt.testBucketsBSONWithMetadata)
	t.Run(
		"system.buckets BSON with metadata and --collection",
		tt.testBucketsBSONWithMetadataAndCollection,
	)
	t.Run("system.buckets BSON file as target with metadata", tt.testBucketsBSONFileAsTarget)
	t.Run("system.buckets BSON file without metadata", tt.testBucketsBSONFileWithoutMetadata)
	t.Run("system.buckets with --nsInclude", tt.testBucketsWithNSInclude)
	t.Run("system.buckets with not-included collection", tt.testBucketsWithNotIncludedCollection)
	t.Run("system.buckets with excluded collection", tt.testBucketsWithExcludedCollection)
	t.Run(
		"system.buckets clustered index with --noIndexRestore",
		tt.testBucketsClusteredIndexNoIndexRestore,
	)
	t.Run("rename system.buckets", tt.testRenameBuckets)
	t.Run("refuse rename of system.bucket", tt.testRefuseRenameBucket)
}

func (tt *timeseriesRestoreTest) testNormalRestore(t *testing.T) {
	t.Run("directory", tt.testNormalRestoreDirectory)
	t.Run("archive", tt.testNormalRestoreArchive)
	t.Run("archive from stdin", tt.testNormalRestoreFromStdin)
}

func (tt *timeseriesRestoreTest) testNormalRestoreDirectory(t *testing.T) {
	withTimeseriesDump(t, tt.session, tt.dbName, func(dir string) {
		args := []string{DirectoryOption, dir}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)
		tt.runTest(t, restore)
	})
}

func (tt *timeseriesRestoreTest) testNormalRestoreArchive(t *testing.T) {
	withTimeseriesDumpArchive(t, tt.session, tt.dbName, func(file string) {
		args := []string{ArchiveOption + "=" + file}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)
		tt.runTest(t, restore)
	})
}

func (tt *timeseriesRestoreTest) testNormalRestoreFromStdin(t *testing.T) {
	withTimeseriesDumpArchive(t, tt.session, tt.dbName, func(file string) {
		args := []string{ArchiveOption + "=-"}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		archiveFile, err := os.Open(file)
		require.NoError(t, err)
		// The archive lives in the temp dir the helper cleans up, and
		// on Windows an open handle would block that cleanup.
		defer archiveFile.Close()

		restore.InputReader = archiveFile
		tt.runTest(t, restore)
	})
}

func (tt *timeseriesRestoreTest) testFailureCases(t *testing.T) {
	t.Run("collection exists", tt.testFailureCollectionExists)
	t.Run("buckets collection exists", tt.testFailureBucketsExists)
}

func (tt *timeseriesRestoreTest) testFailureCollectionExists(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesDump(t, tt.session, tt.dbName, func(dir string) {
		createTimeseries(t, tt.dbName, timeseriesTestColl, tt.session)

		args := []string{DirectoryOption, dir}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.ErrorContains(
			t,
			result.Err,
			"timeseries collection `timeseries_test.foo_ts` already exists on the destination. "+
				"You must remove this collection from the destination or use --drop",
		)
	})
}

func (tt *timeseriesRestoreTest) testFailureBucketsExists(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	// In the 8.0 release, this no longer leads to an error, so
	// there's nothing to test here.
	if tt.serverVersion.GTE(db.Version{8, 0, 0}) {
		t.Skip("this tests a pre-8.0 timeseries behavior")
		return
	}

	withTimeseriesDump(t, tt.session, tt.dbName, func(dir string) {
		tt.testdb.RunCommand(t.Context(), bson.M{"create": tt.bucketsColl.Name()})

		args := []string{DirectoryOption, dir}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.ErrorContains(
			t,
			result.Err,
			"system.buckets collection `timeseries_test.system.buckets.foo_ts` already exists on the "+
				"destination. You must remove this collection from the destination in order to "+
				"restore `timeseries_test.foo_ts`",
		)
	})
}

func (tt *timeseriesRestoreTest) testOplogReplay(t *testing.T) {
	testutil.SkipIfSharded(t, "it replays an oplog, and mongos does not support applyOps")
	testutil.SkipForDisaggregatedStorage(
		t,
		"it replays an oplog, and DSC does not support the applyOps command",
	)
	testutil.SkipUnlessReplicaSet(t)

	withTimeseriesOplogDump(t, tt.session, func(dir, oplogDBName string) {
		args := []string{
			DirectoryOption,
			dir,
			OplogReplayOption,
		}
		restore, err := getRestore(t, testopts.OplogReplayAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.NoError(t, result.Err)
		// The ten bucket documents come from the dump; the fifty appended
		// measurements per bucket come back through applyOps, which does
		// not count the documents it applies as restore successes.
		assert.EqualValues(t, 10, result.Successes)
		assert.Zero(t, result.Failures)

		oplogDB := tt.session.Database(oplogDBName)
		count, err := oplogDB.Collection(timeseriesTestColl).CountDocuments(t.Context(), bson.M{})
		require.NoError(t, err)
		assert.EqualValues(t, 1500, count)

		assert.EqualValues(t, 10, tt.countBuckets(t, oplogDB, timeseriesTestColl))
	})
}

func (tt *timeseriesRestoreTest) testExistingCollWithDrop(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesDump(t, tt.session, tt.dbName, func(dir string) {
		createTimeseries(t, tt.dbName, timeseriesTestColl, tt.session)
		args := []string{
			DirectoryOption,
			dir,
			DropOption,
		}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.NoError(t, result.Err)
		tt.assertSuccess(t, result)
	})
}

func (tt *timeseriesRestoreTest) testNoOptionsRestore(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesDump(t, tt.session, tt.dbName, func(dir string) {
		args := []string{
			DirectoryOption,
			dir,
			NoOptionsRestoreOption,
		}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.ErrorContains(
			t,
			result.Err,
			"cannot specify --noOptionsRestore when restoring timeseries collections",
		)
	})
}

func (tt *timeseriesRestoreTest) testInvalidBuckets(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withCorruptedTimeseriesDump(t, tt.session, tt.serverVersion, tt.dbName, func(dir string) {
		args := []string{
			DirectoryOption,
			dir,
		}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.NoError(t, result.Err)
		assert.Zero(t, result.Successes)
		assert.EqualValues(t, 5, result.Failures)

		tt.assertNoDocs(t)
	})
}

func (tt *timeseriesRestoreTest) testInvalidBucketsWithBypass(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withCorruptedTimeseriesDump(t, tt.session, tt.serverVersion, tt.dbName, func(dir string) {
		args := []string{
			DirectoryOption,
			dir,
			BypassDocumentValidationOption,
		}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.NoError(t, result.Err)
		assert.Zero(t, result.Successes)
		assert.EqualValues(t, 5, result.Failures)

		tt.assertNoDocs(t)
	})
}

func (tt *timeseriesRestoreTest) testBucketsBSONWithMetadata(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesBucketFile(
		t,
		tt.session,
		tt.serverVersion,
		tt.dbName,
		func(dataFile string) {
			args := []string{
				DBOption,
				tt.dbName,
				CollectionOption,
				timeseriesTestColl,
				dataFile,
			}
			restore, err := getRestore(t, testopts.RestoreAuth(), args...)
			require.NoError(t, err)

			result := restore.Restore()
			defer restore.Close()
			require.NoError(t, result.Err)
			tt.assertSuccess(t, result)
		},
	)
}

func (tt *timeseriesRestoreTest) testBucketsBSONWithMetadataAndCollection(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesBucketFile(
		t,
		tt.session,
		tt.serverVersion,
		tt.dbName,
		func(dataFile string) {
			args := []string{
				DBOption,
				tt.dbName,
				CollectionOption,
				"bar_ts",
				dataFile,
			}
			restore, err := getRestore(t, testopts.RestoreAuth(), args...)
			require.NoError(t, err)

			result := restore.Restore()
			defer restore.Close()
			require.NoError(t, result.Err)
			assert.EqualValues(t, 10, result.Successes)
			assert.Zero(t, result.Failures)

			count, err := tt.testdb.Collection("bar_ts").CountDocuments(t.Context(), bson.M{})
			require.NoError(t, err)
			assert.EqualValues(t, 1000, count)

			assert.EqualValues(t, 10, tt.countBuckets(t, tt.testdb, "bar_ts"))
		},
	)
}

func (tt *timeseriesRestoreTest) testBucketsBSONFileAsTarget(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesBucketFile(
		t,
		tt.session,
		tt.serverVersion,
		tt.dbName,
		func(dataFile string) {
			args := []string{dataFile}
			restore, err := getRestore(t, testopts.RestoreAuth(), args...)
			require.NoError(t, err)

			result := restore.Restore()
			defer restore.Close()
			require.NoError(t, result.Err)
			tt.assertSuccess(t, result)
		},
	)
}

func (tt *timeseriesRestoreTest) testBucketsBSONFileWithoutMetadata(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesBucketFile(
		t,
		tt.session,
		tt.serverVersion,
		tt.dbName,
		func(dataFile string) {
			// The restore must not find any metadata, so the bucket file is
			// copied into a directory of its own.
			dir, cleanup := testutil.MakeTempDir(t)
			defer cleanup()
			loneFile := filepath.Join(dir, common.TimeseriesBucketPrefix+timeseriesTestColl+".bson")
			data, err := os.ReadFile(dataFile)
			require.NoError(t, err, "can read the bucket data file")
			require.NoError(
				t,
				os.WriteFile(loneFile, data, 0o600),
				"can copy the bucket data file",
			)

			args := []string{
				DBOption,
				tt.dbName,
				CollectionOption,
				common.TimeseriesBucketPrefix + timeseriesTestColl,
				loneFile,
			}
			restore, err := getRestore(t, testopts.RestoreAuth(), args...)
			require.NoError(t, err)

			result := restore.Restore()
			defer restore.Close()
			require.ErrorContains(
				t,
				result.Err,
				"could not find the timeseries collection metadata file for `timeseries_test.foo_ts`",
			)
		},
	)
}

func (tt *timeseriesRestoreTest) testBucketsWithNSInclude(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesDump(t, tt.session, tt.dbName, func(dir string) {
		args := []string{
			NSIncludeOption,
			tt.dbName + "." + timeseriesTestColl,
			DirectoryOption,
			dir,
		}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.NoError(t, result.Err)
		tt.assertSuccess(t, result)
	})
}

func (tt *timeseriesRestoreTest) testBucketsWithNotIncludedCollection(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesDump(t, tt.session, tt.dbName, func(dir string) {
		args := []string{
			NSIncludeOption,
			tt.dbName + "." + tt.bucketsColl.Name(),
			DirectoryOption,
			dir,
		}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.NoError(t, result.Err)
		assert.Zero(t, result.Successes)
		assert.Zero(t, result.Failures)
		tt.assertNoDocs(t)
	})
}

func (tt *timeseriesRestoreTest) testBucketsWithExcludedCollection(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesDump(t, tt.session, tt.dbName, func(dir string) {
		args := []string{
			NSExcludeOption,
			tt.dbName + "." + timeseriesTestColl,
			DirectoryOption,
			dir,
		}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.NoError(t, result.Err)
		assert.Zero(t, result.Successes)
		assert.Zero(t, result.Failures)
		tt.assertNoDocs(t)
	})
}

func (tt *timeseriesRestoreTest) testBucketsClusteredIndexNoIndexRestore(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesDump(t, tt.session, tt.dbName, func(dir string) {
		args := []string{
			DirectoryOption,
			dir,
			NoIndexRestoreOption,
		}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.NoError(t, result.Err)
		tt.assertSuccess(t, result)

		ctx := t.Context()

		indexes, err := tt.testdb.Collection(timeseriesTestColl).Indexes().List(ctx)
		require.NoError(t, err)
		defer indexes.Close(ctx)

		numIndexes := 0
		for indexes.Next(ctx) {
			numIndexes++
		}

		if restore.serverVersion.GTE(db.Version{6, 3, 0}) {
			assert.EqualValues(
				t,
				numIndexes,
				1,
				"--noIndexRestore should build the index on meta, time by default for time-series collections if server version >= 6.3.0",
			)
		} else {
			assert.Zero(t, numIndexes)
		}

		cur, err := tt.testdb.ListCollections(ctx, bson.M{"name": tt.bucketsColl.Name()})
		require.NoError(t, err)

		for cur.Next(ctx) {
			optVal, err := cur.Current.LookupErr("options")
			require.NoError(t, err)

			optRaw, ok := optVal.DocumentOK()
			require.True(t, ok)

			clusteredIdxVal, err := optRaw.LookupErr("clusteredIndex")
			require.NoError(t, err)

			clusteredIdx := clusteredIdxVal.Boolean()
			assert.True(t, clusteredIdx)
		}
	})
}

func (tt *timeseriesRestoreTest) testRenameBuckets(t *testing.T) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesDump(t, tt.session, tt.dbName, func(dir string) {
		args := []string{
			NSFromOption,
			tt.dbName + "." + timeseriesTestColl,
			NSToOption,
			tt.dbName + ".foo_rename_ts",
			DirectoryOption,
			dir,
		}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.NoError(t, result.Err)
		assert.EqualValues(t, 10, result.Successes)
		assert.Zero(t, result.Failures)

		tt.assertNoDocs(t)

		count, err := tt.testdb.Collection("foo_rename_ts").
			CountDocuments(t.Context(), bson.M{})
		require.NoError(t, err)
		assert.EqualValues(t, 1000, count)

		assert.EqualValues(t, 10, tt.countBuckets(t, tt.testdb, "foo_rename_ts"))
	})
}

func (tt *timeseriesRestoreTest) testRefuseRenameBucket(t *testing.T) {
	// The system.buckets collection should not be renamed if the timeseries collection is not
	// renamed, even if the user tries to rename the system.buckets collection.
	t.Cleanup(func() { tt.dropTestDB(t) })

	withTimeseriesDump(t, tt.session, tt.dbName, func(dir string) {
		renameBucketsName := common.TimeseriesBucketPrefix + "foo_rename_ts"

		args := []string{
			NSFromOption,
			tt.dbName + "." + tt.bucketsColl.Name(),
			NSToOption,
			tt.dbName + "." + renameBucketsName,
			DirectoryOption,
			dir,
		}
		restore, err := getRestore(t, testopts.RestoreAuth(), args...)
		require.NoError(t, err)

		result := restore.Restore()
		defer restore.Close()
		require.NoError(t, result.Err)
		tt.assertSuccess(t, result)

		count, err := tt.testdb.Collection("foo_rename_ts").
			CountDocuments(t.Context(), bson.M{})
		require.NoError(t, err)
		assert.Zero(t, count)

		assert.Zero(t, tt.countBuckets(t, tt.testdb, "foo_rename_ts"))
	})
}

func (tt *timeseriesRestoreTest) runTest(t *testing.T, restore *MongoRestore) {
	t.Cleanup(func() { tt.dropTestDB(t) })

	result := restore.Restore()
	require.NoError(t, result.Err, "can run the restore")
	tt.assertSuccess(t, result)
}

// This checks the result and also counts documents in the data & buckets collections.
func (tt *timeseriesRestoreTest) assertSuccess(t *testing.T, result Result) {
	assert.EqualValues(t, 10, result.Successes)
	assert.EqualValues(t, 0, result.Failures)

	count, err := tt.dataColl.CountDocuments(t.Context(), bson.M{})
	require.NoError(t, err)
	assert.EqualValues(t, 1000, count)

	assert.EqualValues(t, 10, tt.countBuckets(t, tt.testdb, timeseriesTestColl))
}

// This checks that there are no docs in either the data or buckets collections.
func (tt *timeseriesRestoreTest) assertNoDocs(t *testing.T) {
	count, err := tt.dataColl.CountDocuments(t.Context(), bson.M{})
	require.NoError(t, err)
	assert.Zero(t, count)

	assert.Zero(t, tt.countBuckets(t, tt.testdb, timeseriesTestColl))
}

// countBuckets returns the number of underlying timeseries buckets for the given logical
// collection. On servers that support the rawData API (8.3+), the buckets are no longer
// accessible via a separate `system.buckets.*` namespace; direct access is rejected with
// CommandNotSupportedOnLegacyTimeseriesBucketsNamespace. Instead we read them from the logical
// collection using the rawData option.
func (tt *timeseriesRestoreTest) countBuckets(
	t *testing.T,
	database *mongo.Database,
	logicalColl string,
) int64 {
	if tt.serverVersion.SupportsRawData() {
		opts := mopt.Count()
		require.NoError(t, xoptions.SetInternalCountOptions(opts, "rawData", true))
		count, err := database.Collection(logicalColl).
			CountDocuments(t.Context(), bson.M{}, opts)
		require.NoError(t, err)
		return count
	}

	count, err := database.Collection(common.TimeseriesBucketPrefix+logicalColl).
		CountDocuments(t.Context(), bson.M{})
	require.NoError(t, err)
	return count
}

func (tt *timeseriesRestoreTest) dropTestDB(t *testing.T) {
	// t.Context() is canceled before cleanup functions run, and this runs as one, so the
	// drop needs a context that outlives the test.
	err := tt.testdb.Drop(context.Background())
	require.NoError(t, err)
}

func createTimeseries(t *testing.T, dbName, coll string, client *mongo.Client) {
	timeseriesOptions := bson.M{
		"timeField": "ts",
		"metaField": "meta",
	}
	createCmd := bson.D{
		{"create", coll},
		{"timeseries", timeseriesOptions},
	}
	client.Database(dbName).RunCommand(t.Context(), createCmd)
}

// timeseriesTestColl is the collection every timeseries restore test targets;
// it is fixed so the helpers do not thread it through every call site.
const timeseriesTestColl = "foo_ts"

// withTimeseriesBucketFile works like withTimeseriesDump but hands the test
// the bucket data file under its system.buckets-prefixed name. The prefix is
// what marks the file as timeseries data for the --db and --collection
// restore paths on every server, so on viewless servers, whose dumps carry
// the data unprefixed, the file is copied under the prefixed name; both forms
// hold the same bytes.
func withTimeseriesBucketFile(
	t *testing.T,
	client *mongo.Client,
	serverVersion db.Version,
	dbName string,
	testCase func(dataFile string),
) {
	withTimeseriesDump(t, client, dbName, func(dir string) {
		dataFile := filepath.Join(
			dir,
			dbName,
			timeseriesDataCollName(serverVersion, timeseriesTestColl)+".bson",
		)
		prefixed := filepath.Join(
			dir,
			dbName,
			common.TimeseriesBucketPrefix+timeseriesTestColl+".bson",
		)
		if dataFile != prefixed {
			data, err := os.ReadFile(dataFile)
			require.NoError(t, err, "can read the bucket data file")
			require.NoError(
				t,
				os.WriteFile(prefixed, data, 0o600),
				"can copy the data under the bucket name",
			)
		}
		testCase(prefixed)
	})
}

// withTimeseriesDumpArchive works like withTimeseriesDump but produces an
// archive file instead of a dump directory.
func withTimeseriesDumpArchive(
	t *testing.T,
	client *mongo.Client,
	dbName string,
	testCase func(file string),
) {
	seedTimeseries(t, client, dbName)

	dir, cleanup := testutil.MakeTempDir(t)
	defer cleanup()
	file := filepath.Join(dir, "dump.archive")
	runMongodumpWithArgs(t, testopts.BackupAuth(), "--archive="+file, "--db", dbName)

	require.NoError(t, client.Database(dbName).Drop(t.Context()), "can drop the dumped database")

	testCase(file)
}

// withCorruptedTimeseriesDump works like withTimeseriesDump but overwrites
// the bucket data file with documents that are not buckets. The server
// rejects each one with DocumentValidationFailure, whether the insert targets
// system.buckets.<coll> or arrives through the rawData option, so the restore
// reports one failure per document.
func withCorruptedTimeseriesDump(
	t *testing.T,
	client *mongo.Client,
	serverVersion db.Version,
	dbName string,
	testCase func(dir string),
) {
	withTimeseriesDump(t, client, dbName, func(dir string) {
		dataFile := filepath.Join(
			dir,
			dbName,
			timeseriesDataCollName(serverVersion, timeseriesTestColl)+".bson",
		)

		var garbage []byte
		for i := range 5 {
			doc, err := bson.Marshal(bson.D{{"not", fmt.Sprintf("a bucket, number %d", i)}})
			require.NoError(t, err, "can marshal a non-bucket document")
			garbage = append(garbage, doc...)
		}
		require.NoError(
			t,
			os.WriteFile(dataFile, garbage, 0o600),
			"can corrupt the bucket data file",
		)

		testCase(dir)
	})
}

// withTimeseriesOplogDump seeds the timeseries collection in a uniquely-named
// database, snapshots that state with mongodump, appends more measurements,
// captures the replica set's oplog window covering only the appended writes -
// the window mongodump --oplog captures for writes that land during a dump,
// queried out of local.oplog.rs the way withOplogMongoDump does for the
// clustered-index restores - drops the database, and hands the dump directory
// to the test. The dump plus the replayed window restore the final state,
// which is what the fixtures this replaced exercised.
//
// --oplog captures only the writes that land while its own dump runs, so it cannot produce
// this window of writes that landed after the base dump. The query is the same one --oplog
// runs, bounded by the checkpoint instead of a dump start. The behavior under test is
// --oplogReplay; mongodump's --oplog is covered by its own tests.
func withTimeseriesOplogDump(
	t *testing.T,
	client *mongo.Client,
	testCase func(dir, dbName string),
) {
	dbName := uniqueDBName()

	seedTimeseries(t, client, dbName)

	// The uniquely-named database must not outlive the subtest even when one
	// of the steps below fails; the drop further down is the one the restore
	// needs a clean target for, this one is the safety net.
	t.Cleanup(func() {
		_ = client.Database(dbName).Drop(context.Background())
	})

	checkpoint := latestOplogTimestamp(t, client)

	dir, cleanup := testutil.MakeTempDir(t)
	defer cleanup()
	runMongodumpWithArgs(t, testopts.BackupAuth(), "--out", dir, "--db", dbName)

	insertTimeseriesMeasurements(t, client, dbName, 100, 50)

	// The window is bounded by timestamp only, the way mongodump --oplog
	// captures its own window. The writes land under namespaces that vary by
	// version - the collection itself or system.buckets.<coll>, commands on
	// <db>.$cmd, and write batches the server groups into applyOps entries on
	// admin.$cmd - and a namespace filter loses entries on some servers: the
	// 8.3.0-rc4 CI variant captured an empty window through one. Nothing else
	// writes to the cluster while this test runs, so the whole window belongs
	// to it.
	query := map[string]any{
		"ts": map[string]any{
			"$gt": map[string]any{
				"$timestamp": map[string]int64{"t": int64(checkpoint.T), "i": int64(checkpoint.I)},
			},
		},
	}
	q, err := json.Marshal(query)
	require.NoError(t, err, "can marshal the oplog query to JSON")

	bsonFile := runBSONMongodumpForCollection(t, dir, "local", "oplog.rs", "--query", string(q))
	oplog := filepath.Join(dir, "oplog.bson")
	err = os.Rename(bsonFile, oplog)
	require.NoError(t, err, "can rename %s -> %s", bsonFile, oplog)
	err = os.RemoveAll(filepath.Join(dir, "local"))
	require.NoError(t, err, "can remove the local directory mongodump created")

	stat, err := os.Stat(oplog)
	require.NoError(t, err, "can stat the captured oplog window")
	require.Greater(
		t,
		stat.Size(),
		int64(0),
		"the captured oplog window holds ops to replay; an empty window would otherwise only surface as a wrong document count",
	)

	require.NoError(t, client.Database(dbName).Drop(t.Context()), "can drop the seeded database")

	testCase(dir, dbName)
}

// withTimeseriesDump seeds the given timeseries collection, dumps its database
// with mongodump, drops the database, and hands the dump directory to the
// test. The dump is made by the current tools against the current server,
// which is the only dump and restore pairing we support; the fixtures this
// replaces were mongodump output from 5.0.0-rc0, so restoring them into every
// CI variant tested cross-version dump and restore.
func withTimeseriesDump(
	t *testing.T,
	client *mongo.Client,
	dbName string,
	testCase func(dir string),
) {
	seedTimeseries(t, client, dbName)

	dir, cleanup := testutil.MakeTempDir(t)
	defer cleanup()
	runMongodumpWithArgs(t, testopts.BackupAuth(), "--out", dir, "--db", dbName)

	require.NoError(t, client.Database(dbName).Drop(t.Context()), "can drop the dumped database")

	testCase(dir)
}

// timeseriesDataCollName returns the collection whose .bson file carries the
// bucket data in a dump of the given timeseries collection made against this
// server: viewful servers (pre-8.3) store buckets in system.buckets.<coll>
// while viewless servers (8.3+) store them in the collection itself.
func timeseriesDataCollName(serverVersion db.Version, coll string) string {
	if serverVersion.SupportsRawData() {
		return coll
	}
	return common.TimeseriesBucketPrefix + coll
}

// seedTimeseries creates the timeseries collection in the given database and
// seeds a deterministic data set: ten meta values with one hundred
// measurements each, all inside one bucketing interval, which buckets to
// exactly ten buckets holding one thousand measurements on every supported
// server.
func seedTimeseries(t *testing.T, client *mongo.Client, dbName string) {
	createCmd := bson.D{
		{"create", timeseriesTestColl},
		{"timeseries", bson.D{
			{"timeField", "ts"},
			{"metaField", "meta"},
			{"granularity", "seconds"},
		}},
	}
	res := client.Database(dbName).RunCommand(t.Context(), createCmd)
	require.NoError(t, res.Err(), "can create the timeseries collection")

	insertTimeseriesMeasurements(t, client, dbName, 0, 100)
}

// insertTimeseriesMeasurements appends the given number of measurements to
// each of ten devices, with timestamps offset by start seconds into the same
// bucketing interval, so a second round appends to the buckets the first
// round opened.
func insertTimeseriesMeasurements(
	t *testing.T,
	client *mongo.Client,
	dbName string,
	start, count int,
) {
	base := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	measurements := client.Database(dbName).Collection(timeseriesTestColl)
	for d := range 10 {
		docs := make([]any, 0, count)
		for i := range count {
			docs = append(docs, bson.D{
				{"ts", base.Add(time.Duration(start+i) * time.Second)},
				{"meta", bson.D{{"device", fmt.Sprintf("device%d", d)}}},
				{"val", start + i},
			})
		}
		_, err := measurements.InsertMany(t.Context(), docs)
		require.NoError(t, err, "can seed the timeseries measurements")
	}
}

// latestOplogTimestamp returns the timestamp of the newest oplog entry, the
// point a capture of later entries starts from.
func latestOplogTimestamp(t *testing.T, client *mongo.Client) bson.Timestamp {
	opts := mopt.Find().SetSort(bson.D{{"$natural", -1}}).SetLimit(1)
	cursor, err := client.Database("local").Collection("oplog.rs").
		Find(t.Context(), bson.D{}, opts)
	require.NoError(t, err, "can query the oplog tail")
	defer cursor.Close(t.Context())
	if !cursor.Next(t.Context()) {
		t.Fatal("no oplog entries to checkpoint against")
	}
	var entry struct {
		Timestamp bson.Timestamp `bson:"ts"`
	}
	require.NoError(t, cursor.Decode(&entry), "can decode the oplog tail")
	return entry.Timestamp
}

type indexInfo struct {
	name string
	keys []string
}

func TestRestoreClusteredIndex(t *testing.T) {
	require := require.New(t)

	testutil.SkipForDisaggregatedStorage(
		t,
		"it replays an oplog, and DSC does not support the applyOps command",
	)

	session, err := testutil.GetBareSession(t)
	require.NoError(err, "can connect to server")

	fcv := testutil.GetFCV(session)
	if cmp, err := testutil.CompareFCV(fcv, "5.3"); err != nil || cmp < 0 {
		t.Skipf("Requires server with FCV 5.3 or later and we have %s", fcv)
	}

	t.Run("restore from dump with default index name", func(t *testing.T) {
		testRestoreClusteredIndexFromDump(t, "")
	})
	t.Run("restore from dump with custom index name", func(t *testing.T) {
		testRestoreClusteredIndexFromDump(t, "custom index name")
	})

	res := session.Database("admin").RunCommand(t.Context(), bson.M{"replSetGetStatus": 1})
	if res.Err() != nil {
		t.Skip("server is not part of a replicaset so we cannot test restore from oplog")
	}
	t.Run("restore from oplog with default index name", func(t *testing.T) {
		testRestoreClusteredIndexFromOplog(t, "")
	})
	t.Run("restore from oplog with default index name", func(t *testing.T) {
		testRestoreClusteredIndexFromOplog(t, "custom index name")
	})
}

func testRestoreClusteredIndexFromDump(t *testing.T, indexName string) {
	require := require.New(t)

	session, err := testutil.GetBareSession(t)
	require.NoError(err, "can connect to server")

	dbName := uniqueDBName()
	testDB := session.Database(dbName)
	defer func() {
		err = testDB.Drop(t.Context())
		if err != nil {
			t.Fatalf("Failed to drop test database: %v", err)
		}
	}()

	dataLen := createClusteredIndex(t, testDB, indexName)

	withBSONMongodumpForCollection(t, testDB.Name(), "stocks", func(dir string) {
		restore, err := getRestore(t, testopts.RestoreAuth(), DropOption, dir)
		require.NoError(err)
		defer restore.Close()

		result := restore.Restore()
		require.NoError(result.Err, "can run mongorestore")
		require.EqualValues(dataLen, result.Successes, "mongorestore reports %d successes", dataLen)
		require.EqualValues(0, result.Failures, "mongorestore reports 0 failures")

		assertClusteredIndex(t, testDB, indexName)
	})
}

func testRestoreClusteredIndexFromOplog(t *testing.T, indexName string) {
	require := require.New(t)

	session, err := testutil.GetBareSession(t)
	require.NoError(err, "can connect to server")

	dbName := uniqueDBName()
	testDB := session.Database(dbName)
	defer func() {
		err = testDB.Drop(t.Context())
		if err != nil {
			t.Fatalf("Failed to drop test database: %v", err)
		}
	}()

	createClusteredIndex(t, testDB, indexName)

	withOplogMongoDump(t, dbName, "stocks", func(dir string) {
		restore, err := getRestore(
			t,
			testopts.OplogReplayAuth(),
			DropOption,
			OplogReplayOption,
			dir,
		)
		require.NoError(err)
		defer restore.Close()

		result := restore.Restore()
		require.NoError(result.Err, "can run mongorestore")
		require.EqualValues(0, result.Successes, "mongorestore reports 0 successes")
		require.EqualValues(0, result.Failures, "mongorestore reports 0 failures")

		assertClusteredIndex(t, testDB, indexName)
	})
}

func createClusteredIndex(t *testing.T, testDB *mongo.Database, indexName string) int {
	require := require.New(t)

	indexOpts := bson.M{
		"key":    bson.M{"_id": 1},
		"unique": true,
	}
	if indexName != "" {
		indexOpts["name"] = indexName
	}
	createCollCmd := bson.D{
		{Key: "create", Value: "stocks"},
		{Key: "clusteredIndex", Value: indexOpts},
	}
	res := testDB.RunCommand(t.Context(), createCollCmd, nil)
	require.NoError(res.Err(), "can create a clustered collection")

	var r any
	err := res.Decode(&r)
	require.NoError(err)

	stocks := testDB.Collection("stocks")
	stockData := []any{
		bson.M{"ticker": "MDB", "price": 245.33},
		bson.M{"ticker": "GOOG", "price": 2214.91},
		bson.M{"ticker": "BLZE", "price": 6.23},
	}
	_, err = stocks.InsertMany(t.Context(), stockData)
	require.NoError(err, "can insert documents into collection")

	return len(stockData)
}

func assertClusteredIndex(t *testing.T, testDB *mongo.Database, indexName string) {
	require := require.New(t)

	c, err := testDB.ListCollections(t.Context(), bson.M{})
	require.NoError(err, "can get list of collections")

	type collectionRes struct {
		Name    string
		Type    string
		Options bson.M
		Info    bson.D
		IdIndex bson.D
	}

	var collections []collectionRes
	// two Indexes should be created in addition to the _id, foo and foo_2
	for c.Next(t.Context()) {
		var res collectionRes
		decoder := bson.NewDecoder(bson.NewDocumentReader(bytes.NewReader(c.Current)))
		decoder.DefaultDocumentM()
		err = decoder.Decode(&res)
		require.NoError(err, "can decode collection result")
		collections = append(collections, res)
	}

	require.Len(collections, 1, "database has one collection")
	require.Equal("stocks", collections[0].Name, "collection is named stocks")
	idx := clusteredIndexInfo(t, collections[0].Options)
	expectName := indexName
	if expectName == "" {
		expectName = "_id_"
	}
	require.Equal(expectName, idx.name, "index is named '%s'", expectName)
	require.Equal([]string{"_id"}, idx.keys, "index key is the '_id' field")
}

func clusteredIndexInfo(t *testing.T, options bson.M) indexInfo {
	idx, found := options["clusteredIndex"]
	require.True(t, found, "options has key named 'clusteredIndex'")
	require.IsType(t, bson.M{}, idx, "idx value is a bson.M")

	//nolint:errcheck
	idxM := idx.(bson.M)
	name, found := idxM["name"]
	require.True(t, found, "index has a key named 'name'")
	require.IsType(t, "string", name, "key value is a string")

	keys, found := idxM["key"]
	require.True(t, found, "index has a key named 'key'")
	require.IsType(t, bson.M{}, keys, "key value is a bson.M")

	keysM, ok := keys.(bson.M)
	require.True(t, ok)

	var keyNames []string
	for k := range keysM {
		keyNames = append(keyNames, k)
	}

	nameStr, ok := name.(string)
	require.True(t, ok)

	return indexInfo{
		name: nameStr,
		keys: keyNames,
	}
}

func withBSONMongodumpForCollection(
	t *testing.T,
	db string,
	collection string,
	testCase func(string),
) {
	dir, cleanup := testutil.MakeTempDir(t)
	defer cleanup()
	runBSONMongodumpForCollection(t, dir, db, collection)
	testCase(dir)
}

func withOplogMongoDump(t *testing.T, db string, collection string, testCase func(string)) {
	require := require.New(t)

	dir, cleanup := testutil.MakeTempDir(t)
	defer cleanup()

	// This queries the local.oplog.rs collection for commands or CRUD
	// operations on the collection we are testing (which will have a unique
	// name for each test).
	query := map[string]any{
		"$or": []map[string]string{
			{"ns": fmt.Sprintf("%s.$cmd", db)},
			{"ns": fmt.Sprintf("%s.%s", db, collection)},
		},
	}
	q, err := json.Marshal(query)
	require.NoError(err, "can marshal query to JSON")

	// We dump just the documents matching the query using mongodump "normally".
	bsonFile := runBSONMongodumpForCollection(t, dir, "local", "oplog.rs", "--query", string(q))

	// Then we take the BSON dump file and rename it to "oplog.bson" and put
	// it in the root of the dump directory.
	newPath := filepath.Join(dir, "oplog.bson")
	err = os.Rename(bsonFile, newPath)
	require.NoError(err, "can rename %s -> %s", bsonFile, newPath)

	// Finally, we remove the "local" dir created by mongodump so that
	// mongorestore doesn't see it.
	localDir := filepath.Join(dir, "local")
	err = os.RemoveAll(localDir)
	require.NoError(err, "can remove %s", localDir)

	// With all that done, we now have a tree on disk like this:
	//
	// /tmp/mongorestore_test1152384390
	// └── oplog.bson
	//
	// We can run `mongorestore --oplogReplay /tmp/mongorestore_test1152384390`
	// to do a restore from the oplog.bson file.

	testCase(dir)
}

func runBSONMongodumpForCollection(
	t *testing.T,
	dir, db, collection string,
	args ...string,
) string {
	require := require.New(t)
	baseArgs := []string{
		"--out", dir,
		"--db", db,
		"--collection", collection,
	}
	runMongodumpWithArgs(t, testopts.BackupAuth(), append(baseArgs, args...)...)
	bsonFile := filepath.Join(dir, db, fmt.Sprintf("%s.bson", collection))
	_, err := os.Stat(bsonFile)
	require.NoError(err, "dump created BSON data file")
	_, err = os.Stat(filepath.Join(dir, db, fmt.Sprintf("%s.metadata.json", collection)))
	require.NoError(err, "dump created JSON metadata file")
	return bsonFile
}

func runMongodumpWithArgs(t *testing.T, auth options.Auth, args ...string) {
	testutil.EnsureSharedUser(t, auth)
	require := require.New(t)
	cmd := []string{"go", "run", filepath.Join("..", "mongodump", "main")}
	cmd = append(cmd, testopts.ToolCLIArgs(os.Getenv(testopts.URIEnvVar), auth)...)
	cmd = append(cmd, args...)
	out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput()
	cmdStr := strings.Join(cmd, " ")
	require.NoError(err, "can execute command %s with output: %s", cmdStr, out)
	require.NotContains(
		string(out),
		"does not exist",
		"running [%s] does not tell us the namespace does not exist",
		cmdStr,
	)

	// So we can see dump’s output when debugging test failures:
	fmt.Print(string(out))
}

func uniqueDBName() string {
	return fmt.Sprintf("mongorestore_test_%d_%d", os.Getpid(), time.Now().UnixMilli())
}
