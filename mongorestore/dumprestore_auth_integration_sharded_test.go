// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

//go:build integration || sharded

package mongorestore

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mongodb/mongo-tools/common/bsonutil"
	"github.com/mongodb/mongo-tools/common/db"
	"github.com/mongodb/mongo-tools/common/options"
	"github.com/mongodb/mongo-tools/common/testopts"
	"github.com/mongodb/mongo-tools/common/testtype"
	"github.com/mongodb/mongo-tools/common/testutil"
	"github.com/mongodb/mongo-tools/mongodump"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// TestDumpRestoreEnforcesAuthRoles verifies that mongodump requires the backup role and
// mongorestore requires the restore role, and that fine-grained custom roles correctly scope
// per-collection access.
func TestDumpRestoreEnforcesAuthRoles(t *testing.T) {
	testtype.SkipUnlessTestType(t, testtype.AuthTestType)

	const (
		dbName             = "testdr_enforces"
		backupUser         = "enforces_backup"
		restoreUser        = "enforces_restore"
		backupFooUser      = "enforces_backupfoo"
		restoreChesterUser = "enforces_restchester"
		restoreFooUser     = "enforces_restfoo"
	)

	adminClient, err := testutil.GetBareSession(t)
	require.NoError(t, err)
	sessionProvider, _, err := testutil.GetBareSessionProvider(t)
	require.NoError(t, err)
	serverVersion, err := sessionProvider.ServerVersionArray()
	require.NoError(t, err)

	adminDB := adminClient.Database("admin")
	testDB := adminClient.Database(dbName)
	fooColl := testDB.Collection("foo")

	cleanup := func() {
		silentDropUser(adminDB, backupUser)
		silentDropUser(adminDB, restoreUser)
		silentDropUser(adminDB, backupFooUser)
		silentDropUser(adminDB, restoreChesterUser)
		silentDropUser(adminDB, restoreFooUser)
		silentDropRole(testDB, "backupFoo")
		silentDropRole(testDB, "restoreChester")
		silentDropRole(testDB, "restoreFoo")
		_ = testDB.Drop(context.Background())
	}
	cleanup()
	t.Cleanup(cleanup)

	backupActions := bson.A{"find", "listCollections", "listIndexes"}
	restoreActions := bson.A{
		"collMod",
		"createCollection",
		"createIndex",
		"dropCollection",
		"find",
		"insert",
		"listCollections",
		"listIndexes",
	}

	if serverVersion.SupportsRawData() {
		backupActions = append(backupActions, "performRawDataOperations")
		restoreActions = append(restoreActions, "performRawDataOperations")
	}

	mustCreateUser(t, adminDB, backupUser, "password", bson.A{adminRole("backup")})
	mustCreateUser(t, adminDB, restoreUser, "password", bson.A{adminRole("restore")})
	mustCreateRole(t, testDB, "backupFoo", bson.A{
		privilege(dbName, "foo", backupActions),
		privilege(dbName, "", backupActions),
	}, bson.A{})
	mustCreateRole(t, testDB, "restoreChester", bson.A{
		privilege(dbName, "chester", restoreActions),
		privilege(dbName, "", bson.A{"listCollections", "listIndexes"}),
	}, bson.A{})
	mustCreateRole(t, testDB, "restoreFoo", bson.A{
		privilege(dbName, "foo", restoreActions),
		privilege(dbName, "", bson.A{"listCollections", "listIndexes"}),
	}, bson.A{})
	mustCreateUser(t, adminDB, backupFooUser, "password", bson.A{dbRole("backupFoo", dbName)})
	mustCreateUser(
		t,
		adminDB,
		restoreChesterUser,
		"password",
		bson.A{dbRole("restoreChester", dbName)},
	)
	mustCreateUser(t, adminDB, restoreFooUser, "password", bson.A{dbRole("restoreFoo", dbName)})

	sysUsersTotal := sysUsersWhere(t, adminClient, bson.D{})

	_, err = fooColl.InsertOne(context.Background(), bson.D{{Key: "a", Value: 22}})
	require.NoError(t, err)
	require.Equal(t, int64(1), docCount(t, fooColl))

	t.Run("full db requires backup and restore roles", func(t *testing.T) {
		dumpDir, cleanDump := testutil.MakeTempDir(t)
		defer cleanDump()

		dumpOpts := toolOptsForUser(t, backupUser, "password")
		dumpOpts.Namespace = &options.Namespace{DB: dbName}
		require.NoError(t, runDumpFromOptions(t, dumpOpts, dumpDir, nil), "dump with backup user")

		require.NoError(t, fooColl.Drop(context.Background()))

		noAuthOpts := toolOptsNoAuth(t)
		noAuthErr := runRestoreFromOptions(t, noAuthOpts, dumpDir, nil)
		// On MongoDB 4.2 with TLS, the client cert used in CI acts as an implicit intra-cluster
		// x.509 credential, allowing a "no auth" connection to succeed. This was tightened in 4.4,
		// so these assertions are only reliable on 4.4+.
		if serverVersion.GTE(db.Version{4, 4, 0}) {
			assert.ErrorContains(
				t,
				noAuthErr,
				"requires authentication",
				"restore without auth should fail",
			)
			assert.Equal(
				t,
				int64(0),
				docCount(t, fooColl),
				"restore without auth should not insert anything",
			)
		}

		restoreOpts := toolOptsForUser(t, restoreUser, "password")
		require.NoError(
			t,
			runRestoreFromOptions(t, restoreOpts, dumpDir, nil),
			"restore with restore user",
		)
		assert.Equal(t, int64(1), docCount(t, fooColl))

		var doc bson.D
		require.NoError(t, fooColl.FindOne(context.Background(), bson.D{}).Decode(&doc))
		aVal, err := bsonutil.FindValueByKey("a", &doc)
		require.NoError(t, err)
		assert.Equal(t, int32(22), aVal)

		assert.Equal(
			t,
			sysUsersTotal,
			sysUsersWhere(t, adminClient, bson.D{}),
			"system users count should not change after restore",
		)
	})

	t.Run("per collection requires matching custom role", func(t *testing.T) {
		require.Equal(t, int64(1), docCount(t, fooColl),
			"fooColl must have 1 doc (set up by previous subtest)")

		dumpDir, cleanDump := testutil.MakeTempDir(t)
		defer cleanDump()

		backupFooOpts := toolOptsForUser(t, backupFooUser, "password")
		backupFooOpts.Namespace = &options.Namespace{DB: dbName, Collection: "foo"}
		require.NoError(
			t,
			runDumpFromOptions(t, backupFooOpts, dumpDir, nil),
			"dump foo collection with backupFoo user",
		)

		require.NoError(t, fooColl.Drop(context.Background()))

		bsonFilePath := filepath.Join(dumpDir, dbName, "foo.bson")

		restoreChesterOpts := toolOptsForUser(t, restoreChesterUser, "password")
		if serverVersion.GTE(db.Version{4, 4, 0}) {
			assert.ErrorContains(
				t,
				runRestoreFromOptions(t, restoreChesterOpts, bsonFilePath, func(o *Options) {
					o.ToolOptions.Namespace = &options.Namespace{DB: dbName, Collection: "foo"}
				}),
				"not authorized",
				"restore with wrong-collection user should fail",
			)
			assert.Equal(
				t,
				int64(0),
				docCount(t, fooColl),
				"restore with wrong-collection user should not insert anything",
			)
		}

		restoreFooOpts := toolOptsForUser(t, restoreFooUser, "password")
		require.NoError(
			t,
			runRestoreFromOptions(
				t,
				restoreFooOpts,
				bsonFilePath,
				func(o *Options) { o.ToolOptions.Namespace = &options.Namespace{DB: dbName, Collection: "foo"} },
			),
			"restore foo with restoreFoo user",
		)
		assert.Equal(t, int64(1), docCount(t, fooColl))

		var doc bson.D
		require.NoError(t, fooColl.FindOne(context.Background(), bson.D{}).Decode(&doc))
		aVal, err := bsonutil.FindValueByKey("a", &doc)
		require.NoError(t, err)
		assert.Equal(t, int32(22), aVal)

		assert.Equal(
			t,
			sysUsersTotal,
			sysUsersWhere(t, adminClient, bson.D{}),
			"system users count should not change after restore",
		)
	})
}

// TestDumpRestorePreservesAdminUsersAndRoles verifies that user and role definitions stored in the
// admin database survive a round-trip through mongodump and mongorestore, including with --drop.
func TestDumpRestorePreservesAdminUsersAndRoles(t *testing.T) {
	testtype.SkipUnlessTestType(t, testtype.AuthTestType)
	testutil.SkipIfSharded(
		t,
		"its full-cluster restore includes the config database, which mongorestore refuses on a sharded system",
	)

	t.Run("backup and restore roles", func(t *testing.T) {
		dumpRestorePreservesAdminUsersAndRoles(t, "backup", "restore")
	})
	t.Run("root roles", func(t *testing.T) {
		dumpRestorePreservesAdminUsersAndRoles(t, "root", "root")
	})
}

func dumpRestorePreservesAdminUsersAndRoles(t *testing.T, backupRole, restoreRole string) {
	t.Helper()

	const (
		fooDBName   = "testdr_preserves"
		rootUser    = "preserves_root"
		backupUser  = "preserves_backup"
		restoreUser = "preserves_restore"
		testUser    = "preserves_test"
		customRole  = "preserves_custom"
		root2User   = "preserves_root2"   // used in drop_restore_overrides_mutations subtest
		customRole2 = "preserves_custom2" // used in drop_restore_overrides_mutations subtest
	)

	adminClient, err := testutil.GetBareSession(t)
	require.NoError(t, err)

	adminDB := adminClient.Database("admin")
	fooDB := adminClient.Database(fooDBName)
	fooColl := fooDB.Collection("foo")

	cleanup := func() {
		silentDropUser(adminDB, rootUser)
		silentDropUser(adminDB, backupUser)
		silentDropUser(adminDB, restoreUser)
		silentDropUser(adminDB, testUser)
		silentDropUser(adminDB, root2User)
		silentDropRole(adminDB, customRole)
		silentDropRole(adminDB, customRole2)
		_ = fooDB.Drop(context.Background())
	}
	cleanup()
	t.Cleanup(cleanup)

	mustCreateUser(t, adminDB, rootUser, "pass", bson.A{adminRole("root")})
	mustCreateUser(t, adminDB, backupUser, "pass", bson.A{adminRole(backupRole)})
	mustCreateUser(t, adminDB, restoreUser, "pass", bson.A{adminRole(restoreRole)})
	mustCreateRole(
		t,
		adminDB,
		customRole,
		bson.A{privilege(fooDBName, "foo", bson.A{"find"})},
		bson.A{},
	)
	mustCreateUser(t, adminDB, testUser, "pass", bson.A{dbRole(customRole, "admin")})

	// The dump below covers the whole cluster, which includes admin.system.views when another
	// test's timeseries restore left it behind; the backup role cannot read that collection, so
	// it is dropped first. See testutil.DropAdminSystemViews.
	testutil.DropAdminSystemViews(t)

	_, err = fooColl.InsertOne(context.Background(), bson.D{{Key: "word", Value: "tomato"}})
	require.NoError(t, err)

	require.Equal(
		t,
		int64(1),
		sysUsersWhere(t, adminClient, bson.D{{Key: "user", Value: rootUser}}),
		"rootUser setup",
	)
	require.Equal(
		t,
		int64(1),
		sysUsersWhere(t, adminClient, bson.D{{Key: "user", Value: backupUser}}),
		"backupUser setup",
	)
	require.Equal(
		t,
		int64(1),
		sysUsersWhere(t, adminClient, bson.D{{Key: "user", Value: restoreUser}}),
		"restoreUser setup",
	)
	require.Equal(
		t,
		int64(1),
		sysUsersWhere(t, adminClient, bson.D{{Key: "user", Value: testUser}}),
		"testUser setup",
	)
	require.Equal(
		t,
		int64(1),
		sysRolesWhere(t, adminClient, bson.D{{Key: "role", Value: customRole}}),
		"customRole setup",
	)

	dumpDir, cleanDump := testutil.MakeTempDir(t)
	t.Cleanup(cleanDump)

	dumpOpts := toolOptsForUser(t, backupUser, "pass")
	require.NoError(t, runDumpFromOptions(t, dumpOpts, dumpDir, nil))

	require.NoError(t, fooDB.Drop(context.Background()))
	silentDropUser(adminDB, backupUser)
	silentDropUser(adminDB, testUser)
	silentDropRole(adminDB, customRole)

	require.Equal(
		t,
		int64(0),
		sysUsersWhere(t, adminClient, bson.D{{Key: "user", Value: backupUser}}),
		"backupUser dropped",
	)
	require.Equal(
		t,
		int64(0),
		sysUsersWhere(t, adminClient, bson.D{{Key: "user", Value: testUser}}),
		"testUser dropped",
	)
	require.Equal(
		t,
		int64(0),
		sysRolesWhere(t, adminClient, bson.D{{Key: "role", Value: customRole}}),
		"customRole dropped",
	)
	require.Equal(t, int64(0), docCount(t, fooColl), "foo coll dropped")

	restoreOpts := toolOptsForUser(t, restoreUser, "pass")

	t.Run("restore_preserves_users_roles_and_data", func(t *testing.T) {
		require.NoError(t, runRestoreFromOptions(t, restoreOpts, dumpDir, nil))

		assert.Equal(
			t,
			int64(1),
			sysUsersWhere(t, adminClient, bson.D{{Key: "user", Value: rootUser}}),
			"rootUser restored",
		)
		assert.Equal(
			t,
			int64(1),
			sysUsersWhere(t, adminClient, bson.D{{Key: "user", Value: backupUser}}),
			"backupUser restored",
		)
		assert.Equal(
			t,
			int64(1),
			sysUsersWhere(t, adminClient, bson.D{{Key: "user", Value: restoreUser}}),
			"restoreUser restored",
		)
		assert.Equal(
			t,
			int64(1),
			sysUsersWhere(t, adminClient, bson.D{{Key: "user", Value: testUser}}),
			"testUser restored",
		)
		assert.Equal(
			t,
			int64(1),
			sysRolesWhere(t, adminClient, bson.D{{Key: "role", Value: customRole}}),
			"customRole restored",
		)
		assert.Equal(t, int64(1), docCount(t, fooColl), "foo data restored")
	})

	t.Run("drop_restore_overrides_mutations", func(t *testing.T) {
		mustCreateUser(t, adminDB, root2User, "pass", bson.A{adminRole("root")})
		silentDropRole(adminDB, customRole)
		mustCreateRole(t, adminDB, customRole2, bson.A{}, bson.A{})
		silentDropUser(adminDB, rootUser)

		require.NoError(
			t,
			runRestoreFromOptions(
				t,
				restoreOpts,
				dumpDir,
				func(o *Options) { o.OutputOptions.Drop = true },
			),
		)

		assert.Equal(
			t,
			int64(1),
			sysUsersWhere(t, adminClient, bson.D{{Key: "user", Value: rootUser}}),
			"rootUser re-restored",
		)
		assert.Equal(
			t,
			int64(0),
			sysUsersWhere(t, adminClient, bson.D{{Key: "user", Value: root2User}}),
			"root2User dropped",
		)
		assert.Equal(
			t,
			int64(0),
			sysRolesWhere(t, adminClient, bson.D{{Key: "role", Value: customRole2}}),
			"customRole2 dropped",
		)
		assert.Equal(
			t,
			int64(1),
			sysRolesWhere(t, adminClient, bson.D{{Key: "role", Value: customRole}}),
			"customRole re-restored",
		)
	})
}

// TestDumpRestoreSingleDBWithDBUsersAndRoles verifies that the --dumpDbUsersAndRoles and
// --restoreDbUsersAndRoles flags correctly include or exclude per-database user and role
// definitions during single-database dump/restore operations.
func TestDumpRestoreSingleDBWithDBUsersAndRoles(t *testing.T) {
	testutil.SkipIfSharded(
		t,
		"it drops temporary users and roles collections in the admin database, which mongos does not allow",
	)

	t.Run("first_run", func(t *testing.T) {
		dumpRestoreSingleDBWithUsersAndRoles(t)
	})
	t.Run("second_run", func(t *testing.T) {
		dumpRestoreSingleDBWithUsersAndRoles(t)
	})
}

func dumpRestoreSingleDBWithUsersAndRoles(t *testing.T) {
	t.Helper()

	const (
		fooDBName          = "testdr_singledb_foo"
		barDBName          = "testdr_singledb_bar"
		rootUser           = "singledb_root"
		backupUser         = "singledb_backup"
		restoreUser        = "singledb_restore"
		dummyRole          = "singledb_dummy"
		fooUser            = "singledb_foouser"
		fooRole            = "singledb_footole"
		backupFooChestRole = "singledb_foochest_role"
		backupFooChestUser = "singledb_foochest_user"
		fooUser2           = "singledb_foouser2"  // used in drop_restore_overrides subtest
		fooRole2           = "singledb_footole2"  // used in drop_restore_overrides subtest
		barUserName        = "singledb_baruser"   // used in admin_db subtest
		adminUserName      = "singledb_adminuser" // used in admin_db subtest
		barUser2Name       = "singledb_baruser2"  // used in admin_db subtest
	)

	adminClient, err := testutil.GetBareSession(t)
	require.NoError(t, err)

	adminDB := adminClient.Database("admin")
	fooDB := adminClient.Database(fooDBName)
	barDB := adminClient.Database(barDBName)

	cleanup := func() {
		silentDropUser(adminDB, rootUser)
		silentDropUser(adminDB, backupUser)
		silentDropUser(adminDB, restoreUser)
		silentDropUser(adminDB, adminUserName)
		silentDropRole(adminDB, dummyRole)
		silentDropUser(fooDB, fooUser)
		silentDropUser(fooDB, fooUser2)
		silentDropUser(fooDB, backupFooChestUser)
		silentDropRole(fooDB, fooRole)
		silentDropRole(fooDB, fooRole2)
		silentDropRole(fooDB, backupFooChestRole)
		silentDropUser(barDB, barUserName)
		silentDropUser(barDB, barUser2Name)
		_ = fooDB.Drop(context.Background())
		_ = barDB.Drop(context.Background())
	}
	cleanup()
	t.Cleanup(cleanup)

	mustCreateUser(t, adminDB, rootUser, "pass", bson.A{adminRole("root")})
	mustCreateUser(t, adminDB, backupUser, "pass", bson.A{adminRole("backup")})
	mustCreateUser(t, adminDB, restoreUser, "pass", bson.A{adminRole("restore")})
	mustCreateRole(t, adminDB, dummyRole, bson.A{}, bson.A{})
	mustCreateUser(t, fooDB, fooUser, "pass", bson.A{dbRole("readWrite", fooDBName)})
	mustCreateRole(t, fooDB, fooRole, bson.A{}, bson.A{})
	mustCreateRole(
		t,
		fooDB,
		backupFooChestRole,
		bson.A{privilege(fooDBName, "chester", bson.A{"find"})},
		bson.A{},
	)
	mustCreateUser(
		t,
		fooDB,
		backupFooChestUser,
		"pass",
		bson.A{dbRole(backupFooChestRole, fooDBName)},
	)

	sysVersionCountInitial, err := adminClient.Database("admin").
		Collection("system.version").
		CountDocuments(context.Background(), bson.D{})
	require.NoError(t, err)

	// The subtests below dump the admin database and the whole cluster, which include
	// admin.system.views when another test's timeseries restore left it behind; the backup role
	// cannot read that collection, so it is dropped first. See testutil.DropAdminSystemViews.
	testutil.DropAdminSystemViews(t)

	var versionDoc bson.D
	require.NoError(
		t,
		adminClient.Database("admin").
			Collection("system.version").
			FindOne(context.Background(), bson.D{}).
			Decode(&versionDoc),
	)

	barColl := fooDB.Collection("bar")
	_, err = barColl.InsertOne(context.Background(), bson.D{{Key: "a", Value: 1}})
	require.NoError(t, err)
	require.Equal(t, int64(1), docCount(t, barColl))

	// dumpDir is shared across phases 1–4 (foo DB dumps).
	dumpDir, cleanDump := testutil.MakeTempDir(t)
	t.Cleanup(cleanDump)

	// Set by phase 1, read by phases 3–5.
	var fooUserCountAfterRecreate, fooRoleCountAfterRecreate int64

	t.Run("dump without user data omits users and roles", func(t *testing.T) {
		opts := baseDumpOpts(t)
		opts.Namespace = &options.Namespace{DB: fooDBName}
		require.NoError(t, runDumpFromOptions(t, opts, dumpDir, nil))

		require.NoError(t, fooDB.Drop(context.Background()))
		require.NoError(t, fooDB.RunCommand(context.Background(),
			bson.D{{Key: "dropAllUsersFromDatabase", Value: 1}}).Err())
		require.NoError(t, fooDB.RunCommand(context.Background(),
			bson.D{{Key: "dropAllRolesFromDatabase", Value: 1}}).Err())

		restoreOpts := baseRestoreOpts(t)
		require.NoError(
			t,
			runRestoreFromOptions(
				t,
				restoreOpts,
				filepath.Join(dumpDir, fooDBName),
				func(o *Options) { o.ToolOptions.Namespace = &options.Namespace{DB: fooDBName} },
			),
		)

		assert.Equal(t, int64(1), docCount(t, barColl), "data restored")
		assert.Equal(
			t,
			int64(0),
			sysUsersWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
			"no users when dump had no user data",
		)
		assert.Equal(
			t,
			int64(0),
			sysRolesWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
			"no roles when dump had no user data",
		)

		// Re-create foo user and role for subsequent phases.
		mustCreateUser(t, fooDB, fooUser, "pass", bson.A{dbRole("readWrite", fooDBName)})
		mustCreateRole(t, fooDB, fooRole, bson.A{}, bson.A{})
		fooUserCountAfterRecreate = sysUsersWhere(
			t,
			adminClient,
			bson.D{{Key: "db", Value: fooDBName}},
		)
		fooRoleCountAfterRecreate = sysRolesWhere(
			t,
			adminClient,
			bson.D{{Key: "db", Value: fooDBName}},
		)
	})

	t.Run("dump with flag restore without flag ignores user data", func(t *testing.T) {
		opts := baseDumpOpts(t)
		opts.Namespace = &options.Namespace{DB: fooDBName}
		require.NoError(
			t,
			runDumpFromOptions(
				t,
				opts,
				dumpDir,
				func(d *mongodump.MongoDump) { d.OutputOptions.DumpDBUsersAndRoles = true },
			),
		)

		require.NoError(t, fooDB.Drop(context.Background()))
		silentDropUser(fooDB, fooUser)
		silentDropUser(fooDB, backupFooChestUser)
		silentDropRole(fooDB, fooRole)
		silentDropRole(fooDB, backupFooChestRole)

		require.Equal(
			t,
			int64(0),
			sysUsersWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
		)
		require.Equal(
			t,
			int64(0),
			sysRolesWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
		)

		restoreOpts := baseRestoreOpts(t)
		require.NoError(
			t,
			runRestoreFromOptions(
				t,
				restoreOpts,
				filepath.Join(dumpDir, fooDBName),
				func(o *Options) { o.ToolOptions.Namespace = &options.Namespace{DB: fooDBName} },
			),
		)

		assert.Equal(t, int64(1), docCount(t, barColl), "data restored")
		assert.Equal(
			t,
			int64(0),
			sysUsersWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
			"no users when --restoreDbUsersAndRoles omitted",
		)
		assert.Equal(
			t,
			int64(0),
			sysRolesWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
			"no roles when --restoreDbUsersAndRoles omitted",
		)
	})

	t.Run("restore with flag includes users and roles", func(t *testing.T) {
		restoreOpts := baseRestoreOpts(t)
		require.NoError(
			t,
			runRestoreFromOptions(
				t,
				restoreOpts,
				filepath.Join(dumpDir, fooDBName),
				func(o *Options) {
					o.ToolOptions.Namespace = &options.Namespace{DB: fooDBName}
					o.InputOptions.RestoreDBUsersAndRoles = true
				},
			),
		)

		assert.Equal(t, int64(1), docCount(t, barColl), "data present")
		assert.Equal(
			t,
			fooUserCountAfterRecreate,
			sysUsersWhere(
				t,
				adminClient,
				bson.D{{Key: "db", Value: fooDBName}},
			),
			"foo users restored",
		)
		assert.Equal(
			t,
			fooRoleCountAfterRecreate,
			sysRolesWhere(
				t,
				adminClient,
				bson.D{{Key: "db", Value: fooDBName}},
			),
			"foo roles restored",
		)

		var versionDocNow bson.D
		require.NoError(
			t,
			adminClient.Database("admin").
				Collection("system.version").
				FindOne(context.Background(), bson.D{}).
				Decode(&versionDocNow),
		)
		assert.Equal(t, versionDoc, versionDocNow, "version doc unchanged")
	})

	t.Run("drop restore overrides user and role mutations", func(t *testing.T) {
		silentDropUser(fooDB, fooUser)
		mustCreateUser(t, fooDB, fooUser2, "password", bson.A{dbRole("readWrite", fooDBName)})
		silentDropRole(fooDB, fooRole)
		mustCreateRole(t, fooDB, fooRole2, bson.A{}, bson.A{})

		restoreOpts := baseRestoreOpts(t)
		require.NoError(
			t,
			runRestoreFromOptions(
				t,
				restoreOpts,
				filepath.Join(dumpDir, fooDBName),
				func(o *Options) {
					o.ToolOptions.Namespace = &options.Namespace{DB: fooDBName}
					o.InputOptions.RestoreDBUsersAndRoles = true
					o.OutputOptions.Drop = true
				},
			),
		)

		assert.Equal(t, int64(1), docCount(t, barColl), "data restored")
		assert.Equal(
			t,
			fooUserCountAfterRecreate,
			sysUsersWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
			"foo users",
		)
		assert.Equal(
			t,
			int64(1),
			sysUsersWhere(
				t,
				adminClient,
				bson.D{{Key: "user", Value: fooUser}, {Key: "db", Value: fooDBName}},
			),
			"original fooUser restored",
		)
		assert.Equal(
			t,
			fooRoleCountAfterRecreate,
			sysRolesWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
			"foo roles",
		)
		assert.Equal(
			t,
			int64(1),
			sysRolesWhere(
				t,
				adminClient,
				bson.D{{Key: "role", Value: fooRole}, {Key: "db", Value: fooDBName}},
			),
			"original fooRole restored",
		)

		var versionDocNow bson.D
		require.NoError(t, adminClient.Database("admin").Collection("system.version").
			FindOne(context.Background(), bson.D{}).Decode(&versionDocNow))
		assert.Equal(t, versionDoc, versionDocNow, "version doc unchanged")
	})

	t.Run("admin db dump captures cross db users and roles", func(t *testing.T) {
		mustCreateUser(t, barDB, barUserName, "pwd", bson.A{})
		mustCreateUser(t, adminDB, adminUserName, "pwd", bson.A{})

		adminUserCountForDump := sysUsersWhere(t, adminClient, bson.D{{Key: "db", Value: "admin"}})

		adminDumpDir, cleanAdminDump := testutil.MakeTempDir(t)
		defer cleanAdminDump()

		opts := baseDumpOpts(t)
		opts.Namespace = &options.Namespace{DB: "admin"}
		require.NoError(t, runDumpFromOptions(t, opts, adminDumpDir, nil))

		mustCreateUser(t, barDB, barUser2Name, "pwd", bson.A{})
		silentDropUser(fooDB, fooUser)
		// Drop only the test users we own in admin — never all admin users, as that
		// would delete the mongod admin account and break subsequent connections.
		silentDropUser(adminDB, rootUser)
		silentDropUser(adminDB, backupUser)
		silentDropUser(adminDB, restoreUser)
		silentDropUser(adminDB, adminUserName)

		restoreOpts := baseRestoreOpts(t)
		require.NoError(
			t,
			runRestoreFromOptions(
				t,
				restoreOpts,
				filepath.Join(adminDumpDir, "admin"),
				func(o *Options) {
					o.ToolOptions.Namespace = &options.Namespace{DB: "admin"}
					o.OutputOptions.Drop = true
				},
			),
		)

		assert.Equal(
			t,
			fooUserCountAfterRecreate,
			sysUsersWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
			"foo users restored via admin db restore",
		)
		assert.Equal(
			t,
			fooRoleCountAfterRecreate,
			sysRolesWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
			"foo roles restored via admin db restore",
		)
		assert.Equal(
			t,
			int64(1),
			sysUsersWhere(
				t,
				adminClient,
				bson.D{{Key: "user", Value: barUserName}},
			),
			"bar user restored",
		)
		assert.Equal(
			t,
			int64(0),
			sysUsersWhere(
				t,
				adminClient,
				bson.D{{Key: "user", Value: barUser2Name}},
			),
			"bar user2 dropped",
		)
		assert.Equal(
			t,
			adminUserCountForDump,
			sysUsersWhere(
				t,
				adminClient,
				bson.D{{Key: "db", Value: "admin"}},
			),
			"admin users restored",
		)

		var versionDocNow bson.D
		require.NoError(
			t,
			adminClient.Database("admin").
				Collection("system.version").
				FindOne(context.Background(), bson.D{}).
				Decode(&versionDocNow),
		)
		assert.Equal(t, versionDoc, versionDocNow, "version doc unchanged")
	})

	t.Run("full dump restore preserves all users and roles", func(t *testing.T) {
		allDumpDir, cleanAllDump := testutil.MakeTempDir(t)
		defer cleanAllDump()

		// Capture counts right before the dump so assertions reflect actual state.
		fooUserCount := sysUsersWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}})
		fooRoleCount := sysRolesWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}})
		adminUserCount := sysUsersWhere(t, adminClient, bson.D{{Key: "db", Value: "admin"}})
		adminRoleCount := sysRolesWhere(t, adminClient, bson.D{{Key: "db", Value: "admin"}})

		opts := baseDumpOpts(t)
		opts.Namespace = &options.Namespace{}
		require.NoError(t, runDumpFromOptions(t, opts, allDumpDir, nil))

		require.NoError(t, fooDB.Drop(context.Background()))
		silentDropUser(fooDB, fooUser)
		silentDropUser(fooDB, backupFooChestUser)
		silentDropRole(fooDB, fooRole)
		silentDropRole(fooDB, backupFooChestRole)

		require.Equal(
			t,
			int64(0),
			sysUsersWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
		)
		require.Equal(
			t,
			int64(0),
			sysRolesWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
		)

		restoreOpts := baseRestoreOpts(t)
		require.NoError(t, runRestoreFromOptions(t, restoreOpts, allDumpDir, nil))

		assert.Equal(t, int64(1), docCount(t, barColl), "data restored")
		assert.Equal(
			t,
			fooUserCount,
			sysUsersWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
			"foo users",
		)
		assert.Equal(
			t,
			fooRoleCount,
			sysRolesWhere(t, adminClient, bson.D{{Key: "db", Value: fooDBName}}),
			"foo roles",
		)
		assert.Equal(
			t,
			adminUserCount,
			sysUsersWhere(t, adminClient, bson.D{{Key: "db", Value: "admin"}}),
			"admin users",
		)
		assert.Equal(
			t,
			adminRoleCount,
			sysRolesWhere(t, adminClient, bson.D{{Key: "db", Value: "admin"}}),
			"admin roles",
		)

		sysVersionCountNow, err := adminClient.Database("admin").
			Collection("system.version").
			CountDocuments(context.Background(), bson.D{})
		require.NoError(t, err)
		assert.Equal(
			t,
			sysVersionCountInitial,
			sysVersionCountNow,
			"system.version count unchanged",
		)

		var versionDocNow bson.D
		require.NoError(
			t,
			adminClient.Database("admin").
				Collection("system.version").
				FindOne(context.Background(), bson.D{}).
				Decode(&versionDocNow),
		)
		assert.Equal(t, versionDoc, versionDocNow, "version doc unchanged")
	})
}

// TestRestoreWithDBUserPreservesIndexes covers the parts of the legacy
// TestDumpDBUsersAndRolesIsScopedToOneDB checks that `--dumpDbUsersAndRoles` and
// `--restoreDbUsersAndRoles` only affect the named database's users and roles. Every database's
// definitions live together in admin.system.users and admin.system.roles, so a dump scoped to one
// database has to pick out its own and a restore has to put back only those.
func TestDumpDBUsersAndRolesIsScopedToOneDB(t *testing.T) {
	testutil.SkipIfSharded(
		t,
		"it drops temporary users and roles collections in the admin database, which mongos does not allow",
	)

	const (
		dumpedDBName = "testdr_scoped_dumped"
		otherDBName  = "testdr_scoped_other"
		dumpedUser   = "scoped_dumped_user"
		dumpedRole   = "scoped_dumped_role"
		otherUser    = "scoped_other_user"
		otherRole    = "scoped_other_role"
	)

	client, err := testutil.GetBareSession(t)
	require.NoError(t, err, "can connect to the test server")

	dumpedDB := client.Database(dumpedDBName)
	otherDB := client.Database(otherDBName)

	dropUsersAndRoles := func() {
		silentDropUser(dumpedDB, dumpedUser)
		silentDropRole(dumpedDB, dumpedRole)
		silentDropUser(otherDB, otherUser)
		silentDropRole(otherDB, otherRole)
	}
	cleanup := func() {
		dropUsersAndRoles()
		_ = dumpedDB.Drop(context.Background())
		_ = otherDB.Drop(context.Background())
	}
	cleanup()
	t.Cleanup(cleanup)

	createUserAndRole := func(db *mongo.Database, user, role string) {
		mustCreateRole(t, db, role, bson.A{privilege(db.Name(), "", bson.A{"find"})}, bson.A{})
		mustCreateUser(t, db, user, "pass", bson.A{dbRole(role, db.Name())})
	}
	createUserAndRole(dumpedDB, dumpedUser, dumpedRole)
	createUserAndRole(otherDB, otherUser, otherRole)

	coll := dumpedDB.Collection("bar")
	_, err = coll.InsertOne(context.Background(), bson.D{{"a", 1}})
	require.NoError(t, err, "seeding the collection in the database that gets dumped")

	dumpDir, cleanDump := testutil.MakeTempDir(t)
	t.Cleanup(cleanDump)

	dumpOpts := baseDumpOpts(t)
	dumpOpts.Namespace = &options.Namespace{DB: dumpedDBName}
	require.NoError(
		t,
		runDumpFromOptions(t, dumpOpts, dumpDir, func(d *mongodump.MongoDump) {
			d.OutputOptions.DumpDBUsersAndRoles = true
		}),
		"dumping one database together with its users and roles",
	)

	dropUsersAndRoles()
	require.NoError(
		t,
		coll.Drop(context.Background()),
		"clearing the data so the restore has to bring it back",
	)

	restoreOpts := baseRestoreOpts(t)
	require.NoError(
		t,
		runRestoreFromOptions(
			t,
			restoreOpts,
			filepath.Join(dumpDir, dumpedDBName),
			func(o *Options) {
				o.ToolOptions.Namespace = &options.Namespace{DB: dumpedDBName}
				o.InputOptions.RestoreDBUsersAndRoles = true
			},
		),
		"restoring one database together with its users and roles",
	)

	assert.Equal(
		t,
		int64(1),
		docCount(t, coll),
		"the dumped database's data comes back",
	)
	assert.Equal(
		t,
		int64(1),
		sysUsersWhere(t, client, bson.D{{"user", dumpedUser}, {"db", dumpedDBName}}),
		"the dumped database's user comes back",
	)
	assert.Equal(
		t,
		int64(1),
		sysRolesWhere(t, client, bson.D{{"role", dumpedRole}, {"db", dumpedDBName}}),
		"the dumped database's role comes back",
	)
	assert.Equal(
		t,
		int64(0),
		sysUsersWhere(t, client, bson.D{{"user", otherUser}, {"db", otherDBName}}),
		"the other database's user is left out",
	)
	assert.Equal(
		t,
		int64(0),
		sysRolesWhere(t, client, bson.D{{"role", otherRole}, {"db", otherDBName}}),
		"the other database's role is left out",
	)
}

// TestDropRestoreDropsTheUserItAuthenticatedAs checks that when `--drop` is passed to mongorestore
// with the admin database, the restore runs to completion even when the user it is authenticated as
// is absent from the dump, and so is one of the things --drop removes. mongorestore stages users
// and roles in temporary collections and merges them at the very end, which is what keeps the
// connection it is working over usable until then.
func TestDropRestoreDropsTheUserItAuthenticatedAs(t *testing.T) {
	testtype.SkipUnlessTestType(t, testtype.AuthTestType)
	testutil.SkipIfSharded(
		t,
		"it drops temporary users and roles collections in the admin database, which mongos does not allow",
	)

	const (
		backupUser  = "dropauth_backup"
		restoreUser = "dropauth_restore"
		dumpedRole  = "dropauth_extra"
		collName    = "dropauth_data"
		password    = "password"
	)

	adminClient, err := testutil.GetBareSession(t)
	require.NoError(t, err, "can connect to the test server")

	adminDB := adminClient.Database("admin")
	coll := adminDB.Collection(collName)

	cleanup := func() {
		silentDropUser(adminDB, backupUser)
		silentDropUser(adminDB, restoreUser)
		silentDropRole(adminDB, dumpedRole)
		_ = coll.Drop(context.Background())
		// The restore loses its authorization the moment it drops its own user, so
		// its own cleanup of these cannot go through and they outlive it.
		_ = adminDB.Collection("tempusers").Drop(context.Background())
		_ = adminDB.Collection("temproles").Drop(context.Background())
	}
	cleanup()
	t.Cleanup(cleanup)

	mustCreateUser(t, adminDB, backupUser, password, bson.A{adminRole("backup")})
	mustCreateRole(t, adminDB, dumpedRole, bson.A{privilege("admin", "", bson.A{"find"})}, bson.A{})

	dumpedIDs := insertDocsWithIDs(t, coll, 0, 10)

	dumpDir, cleanDump := testutil.MakeTempDir(t)
	t.Cleanup(cleanDump)

	dumpOpts := toolOptsForUser(t, backupUser, password)
	dumpOpts.Namespace = &options.Namespace{DB: "admin"}
	require.NoError(
		t,
		runDumpFromOptions(t, dumpOpts, dumpDir, nil),
		"dumping admin as the backup user",
	)

	_, err = coll.DeleteMany(context.Background(), bson.D{})
	require.NoError(t, err, "clearing the documents the dump captured")

	// Created after the dump, so the dump holds no record of it. That is what makes
	// the restore below drop the very user it is authenticated as.
	mustCreateUser(t, adminDB, restoreUser, password, bson.A{adminRole("restore")})

	insertDocsWithIDs(t, coll, len(dumpedIDs), 10)

	restoreOpts := toolOptsForUser(t, restoreUser, password)
	require.NoError(
		t,
		runRestoreFromOptions(t, restoreOpts, filepath.Join(dumpDir, "admin"), func(o *Options) {
			o.ToolOptions.Namespace = &options.Namespace{DB: "admin"}
			o.OutputOptions.Drop = true
		}),
		"the restore finishes even though it drops the user it authenticated as",
	)

	assert.Equal(
		t,
		dumpedIDs,
		documentIDs(t, coll),
		"the dumped documents replace the ones --drop discarded",
	)
	assert.Equal(
		t,
		int64(0),
		sysUsersWhere(t, adminClient, bson.D{{"user", restoreUser}}),
		"the user that was absent from the dump is gone once the restore is done",
	)
	assert.Equal(
		t,
		int64(1),
		sysUsersWhere(t, adminClient, bson.D{{"user", backupUser}}),
		"the user that was in the dump is still there",
	)
	assert.Equal(
		t,
		int64(1),
		sysRolesWhere(t, adminClient, bson.D{{"role", dumpedRole}}),
		"the role that was in the dump is still there",
	)
}

// restorewithauth.js (SERVER-4972) that TestDumpRestoreEnforcesAuthRoles does
// not: that a restore without credentials against an auth-enabled server is
// rejected and inserts nothing, and that restoring as a non-admin,
// per-database user still preserves secondary indexes on the round trip. A
// collection with an extra index ends up with both _id and that index, while
// a collection with only _id keeps just _id.
func TestRestoreWithDBUserPreservesIndexes(t *testing.T) {
	testtype.SkipUnlessTestType(t, testtype.AuthTestType)

	const (
		dbName = "testdr_restorewithauth"
		dbUser = "restorewithauth_user"
	)

	adminClient, err := testutil.GetBareSession(t)
	require.NoError(t, err)
	sessionProvider, _, err := testutil.GetBareSessionProvider(t)
	require.NoError(t, err)
	serverVersion, err := sessionProvider.ServerVersionArray()
	require.NoError(t, err)

	adminDB := adminClient.Database("admin")
	testDB := adminClient.Database(dbName)
	barColl := testDB.Collection("bar")
	bazColl := testDB.Collection("baz")

	cleanup := func() {
		silentDropUser(adminDB, dbUser)
		_ = testDB.Drop(context.Background())
	}
	cleanup()
	t.Cleanup(cleanup)

	ctx := context.Background()
	for i := range 4 {
		_, err = barColl.InsertOne(ctx, bson.D{{Key: "x", Value: i}})
		require.NoError(t, err)
		_, err = bazColl.InsertOne(ctx, bson.D{{Key: "x", Value: i}})
		require.NoError(t, err)
	}
	_, err = barColl.Indexes().
		CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "x", Value: 1}}})
	require.NoError(t, err, "creating secondary index on bar")

	// readWrite includes the createCollection/createIndex/insert privileges that
	// mongorestore needs to restore data and indexes into a single database.
	mustCreateUser(t, adminDB, dbUser, "password", bson.A{dbRole("readWrite", dbName)})

	dumpDir, cleanDump := testutil.MakeTempDir(t)
	defer cleanDump()

	dumpOpts := baseDumpOpts(t)
	dumpOpts.Namespace = &options.Namespace{DB: dbName}
	require.NoError(t, runDumpFromOptions(t, dumpOpts, dumpDir, nil), "dump db as admin")

	require.NoError(t, testDB.Drop(ctx), "dropping db before restore")

	noAuthOpts := toolOptsNoAuth(t)
	noAuthErr := runRestoreFromOptions(t, noAuthOpts, dumpDir, nil)
	// On MongoDB 4.2 with TLS, the client cert used in CI acts as an implicit intra-cluster
	// x.509 credential, allowing a "no auth" connection to succeed. This was tightened in 4.4,
	// so these assertions are only reliable on 4.4+.
	if serverVersion.GTE(db.Version{4, 4, 0}) {
		assert.ErrorContains(
			t,
			noAuthErr,
			"requires authentication",
			"restore without credentials should fail",
		)
		assert.Equal(
			t,
			int64(0),
			docCount(t, barColl),
			"restore without credentials should not insert anything",
		)
	}

	restoreOpts := toolOptsForUser(t, dbUser, "password")
	require.NoError(
		t,
		runRestoreFromOptions(t, restoreOpts, dumpDir, nil),
		"restore as a non-admin per-db user",
	)

	assert.Equal(t, int64(4), docCount(t, barColl), "bar restored with 4 documents")
	assert.Equal(t, int64(4), docCount(t, bazColl), "baz restored with 4 documents")
	assert.Equal(t, 2, countIndexes(t, barColl), "bar has _id and x indexes after restore")
	assert.Equal(t, 1, countIndexes(t, bazColl), "baz has only its _id index after restore")
}

// TestDumpAdminSystemProfileAsBackupUser checks that a user holding only the backup role can dump
// the admin database along with admin.system.profile, and that what lands on disk is readable
// profiler data. admin is the one database whose system collections are dumped:
// `shouldSkipSystemNamespace` leaves out only `admin.system.keys`, while for every other database
// it skips `system.*`.
func TestDumpAdminSystemProfileAsBackupUser(t *testing.T) {
	testtype.SkipUnlessTestType(t, testtype.AuthTestType)
	testutil.SkipIfSharded(
		t,
		"a mongos cannot drop collections in the admin database, and the profile command does not run through it",
	)

	const (
		backupUser = "dumpauth_backup"
		backupPass = "password"
		collName   = "dumpauth_testcol"
		docCount   = 100
	)

	adminClient, err := testutil.GetBareSession(t)
	require.NoError(t, err)

	adminDB := adminClient.Database("admin")
	coll := adminDB.Collection(collName)

	t.Cleanup(func() {
		silentDropUser(adminDB, backupUser)
		require.NoError(t, coll.Drop(context.Background()), "dropping the test collection")
	})
	mustCreateUser(t, adminDB, backupUser, backupPass, bson.A{adminRole("backup")})

	// Profiling has to be on for the server to write admin.system.profile at all, and it is global
	// to the database, so it is put back the way it was found. The profile collection can only be
	// dropped while profiling is off, and it is capped, so clearing it here is what keeps entries
	// from earlier runs of this test out of the assertions below.
	previousLevel := setProfilingLevel(t, adminDB, 0)
	profileColl := adminDB.Collection("system.profile")
	require.NoError(
		t,
		profileColl.Drop(context.Background()),
		"can clear admin.system.profile before profiling this run",
	)
	setProfilingLevel(t, adminDB, 2)
	t.Cleanup(func() { setProfilingLevel(t, adminDB, previousLevel) })

	docs := make([]any, 0, docCount)
	for i := range docCount {
		docs = append(docs, bson.D{{"x", i}})
	}
	_, err = coll.InsertMany(context.Background(), docs)
	require.NoError(t, err, "can insert the documents whose inserts get profiled")

	profiledNS := adminDB.Name() + "." + collName
	profiledInserts, err := profileColl.CountDocuments(
		context.Background(),
		bson.D{{"ns", profiledNS}, {"op", "insert"}},
	)
	require.NoError(t, err, "can count the profile entries for this run's inserts")
	require.Positive(t, profiledInserts, "profiling recorded this run's inserts")

	dumpDir, cleanDump := testutil.MakeTempDir(t)
	defer cleanDump()

	opts := toolOptsForUser(t, backupUser, backupPass)
	opts.Namespace = &options.Namespace{DB: "admin"}
	// The dump covers the whole admin database, which includes admin.system.views when another
	// test's timeseries restore left it behind; the backup role cannot read that collection, so
	// it is dropped first. See testutil.DropAdminSystemViews.
	testutil.DropAdminSystemViews(t)
	require.NoError(
		t,
		runDumpFromOptions(t, opts, dumpDir, nil),
		"a user holding only the backup role can dump the admin database",
	)

	// Counting the entries that record this run's own inserts, rather than only checking that the
	// file parses as BSON, is what tells profiler data apart from anything else that might have
	// landed at this path.
	profileEntries := readBSONFile(t, filepath.Join(dumpDir, "admin", "system.profile.bson"))
	assert.Positive(
		t,
		insertEntriesForNS(profileEntries, profiledNS),
		"the dumped admin.system.profile holds the profiler's record of this run's inserts",
	)

	assert.Len(
		t,
		readBSONFile(t, filepath.Join(dumpDir, "admin", collName+".bson")),
		docCount,
		"the dump also holds the ordinary collection in admin",
	)
}

// TestDumpRestoreOplogReplayPrivileges pins down what `mongorestore --oplogReplay` actually
// requires. The documentation says the built-in restore role is not enough and prescribes a
// user-defined role with anyAction on anyResource. The subtests check both identities against
// the noop fixture, whose oplog entries create an ordinary collection and insert one document
// into it.
func TestDumpRestoreOplogReplayPrivileges(t *testing.T) {
	testtype.SkipUnlessTestType(t, testtype.AuthTestType)
	testutil.SkipIfSharded(t, "it replays an oplog, and mongos does not support applyOps")
	testutil.SkipForDisaggregatedStorage(
		t,
		"it replays an oplog, and DSC does not support the applyOps command",
	)

	sessionProvider, _, err := testutil.GetBareSessionProvider(t)
	require.NoError(t, err)
	serverVersion, err := sessionProvider.ServerVersionArray()
	require.NoError(t, err)

	const (
		restoreUser     = "oplogpriv_restore"
		restorePassword = "oplogpriv_restore-password"
	)

	adminClient, err := testutil.GetBareSession(t)
	require.NoError(t, err)
	adminDB := adminClient.Database("admin")
	dataColl := adminClient.Database("test").Collection("data")

	cleanup := func() {
		silentDropUser(adminDB, restoreUser)
		_ = dataColl.Drop(context.Background())
	}
	cleanup()
	t.Cleanup(cleanup)

	replayedCount := func(t *testing.T) int64 {
		t.Helper()
		count, err := dataColl.CountDocuments(context.Background(), bson.D{})
		require.NoError(t, err, "counting the documents the oplog replay inserted")
		return count
	}

	t.Run("the restore role alone", func(t *testing.T) {
		require.NoError(t, dataColl.Drop(context.Background()), "dropping the replay target")
		mustCreateUser(t, adminDB, restoreUser, restorePassword, bson.A{adminRole("restore")})

		result := runRestore(
			t,
			options.Auth{Username: restoreUser, Password: restorePassword, Source: "admin"},
			OplogReplayOption,
			DirectoryOption, "testdata/dump_with_noop_in_oplog",
		)

		// applyOps authorization changed in 4.4. On 4.2 the command is closed to every
		// assignable role, which is what the documentation's anyAction-on-anyResource
		// prescription describes. From 4.4 on, the server authorizes each op individually, so
		// the restore role's createCollection and insert grants cover an ordinary-collection
		// oplog.
		if serverVersion.LT(db.Version{4, 4, 0}) {
			require.ErrorContains(
				t,
				result.Err,
				"not authorized",
				"on 4.2 the restore role cannot replay even an ordinary-collection oplog",
			)
			assert.EqualValues(
				t,
				0,
				replayedCount(t),
				"no oplog entry is applied under the restore role on 4.2",
			)
			return
		}

		require.NoError(
			t,
			result.Err,
			"an oplog of create and insert ops on an ordinary collection replays under the restore role on 4.4+",
		)
		assert.EqualValues(
			t,
			1,
			replayedCount(t),
			"the oplog's insert is applied under the restore role on 4.4+",
		)
	})

	t.Run("the documented anyAction on anyResource role", func(t *testing.T) {
		require.NoError(t, dataColl.Drop(context.Background()), "dropping the replay target")

		result := runRestore(
			t,
			testopts.OplogReplayAuth(),
			OplogReplayOption,
			DirectoryOption, "testdata/dump_with_noop_in_oplog",
		)
		require.NoError(
			t,
			result.Err,
			"oplog replay succeeds as the user holding the documented anyAction-on-anyResource role",
		)
		assert.EqualValues(
			t,
			1,
			replayedCount(t),
			"the oplog's insert is applied as the anyAction-on-anyResource user",
		)
	})
}

// TestDumpRestoreSystemProfileInDump checks that restoring a dump whose admin database holds
// profiler data needs nothing beyond the restore role. The mongorestore documentation claims
// dbAdmin-level privileges are needed because the program would create the target's
// system.profile collection, but mongorestore has skipped system.profile data and metadata
// outright since TOOLS-717.
func TestDumpRestoreSystemProfileInDump(t *testing.T) {
	testtype.SkipUnlessTestType(t, testtype.AuthTestType)
	testutil.SkipIfSharded(
		t,
		"a mongos cannot drop collections in the admin database, so the precondition that the target lacks system.profile cannot be established",
	)

	const (
		restoreUser     = "sysprofile_restore"
		restorePassword = "password"
		dbName          = "testdr_sysprofile"
	)

	adminClient, err := testutil.GetBareSession(t)
	require.NoError(t, err)
	adminDB := adminClient.Database("admin")
	testDB := adminClient.Database(dbName)

	cleanup := func() {
		silentDropUser(adminDB, restoreUser)
		_ = testDB.Drop(context.Background())
	}
	cleanup()
	t.Cleanup(cleanup)

	mustCreateUser(t, adminDB, restoreUser, restorePassword, bson.A{adminRole("restore")})

	// The documentation's scenario needs a target that lacks admin.system.profile, so put the
	// database back in that state: profiling has to be off for the collection to be droppable.
	previousLevel := setProfilingLevel(t, adminDB, 0)
	t.Cleanup(func() { setProfilingLevel(t, adminDB, previousLevel) })
	require.NoError(
		t,
		adminDB.Collection("system.profile").Drop(context.Background()),
		"dropping admin.system.profile",
	)

	dumpDir, cleanDump := testutil.MakeTempDir(t)
	defer cleanDump()
	adminDumpDir := filepath.Join(dumpDir, "admin")
	dataDumpDir := filepath.Join(dumpDir, dbName)
	for _, dir := range []string{adminDumpDir, dataDumpDir} {
		require.NoError(t, os.MkdirAll(dir, 0755), "creating %#q in the dump", dir)
	}

	writeBSONCollectionFile(
		t,
		filepath.Join(adminDumpDir, "system.profile.bson"),
		bson.D{{Key: "op", Value: "insert"}, {Key: "ns", Value: "admin.foo"}},
	)
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(adminDumpDir, "system.profile.metadata.json"),
			[]byte(`{"options":{"capped":true,"size":1048576},"indexes":[]}`),
			0644,
		),
		"writing the system.profile metadata file",
	)
	writeBSONCollectionFile(
		t,
		filepath.Join(dataDumpDir, "bar.bson"),
		bson.D{{Key: "_id", Value: 1}},
	)
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(dataDumpDir, "bar.metadata.json"),
			[]byte(`{"options":{},"indexes":[]}`),
			0644,
		),
		"writing the bar metadata file",
	)

	result := runRestore(
		t,
		options.Auth{Username: restoreUser, Password: restorePassword, Source: "admin"},
		DirectoryOption, dumpDir,
	)
	require.NoError(
		t,
		result.Err,
		"a restore-role user can restore a dump containing admin.system.profile",
	)
	assert.EqualValues(t, 1, result.Successes, "the ordinary collection is restored")
	assert.EqualValues(
		t,
		0,
		result.Failures,
		"nothing fails: system.profile is skipped, not rejected",
	)

	barCount, err := testDB.Collection("bar").CountDocuments(context.Background(), bson.D{})
	require.NoError(t, err, "counting the restored documents")
	assert.EqualValues(t, 1, barCount, "the ordinary collection's data is restored")

	adminCollNames, err := adminDB.ListCollectionNames(context.Background(), bson.D{})
	require.NoError(t, err, "listing the admin database's collections")
	assert.NotContains(
		t,
		adminCollNames,
		"system.profile",
		"system.profile is not created, matching its data being skipped",
	)
}

// insertEntriesForNS counts the profiler entries that record an insert into ns.
func insertEntriesForNS(entries []bson.D, ns string) int {
	matches := 0
	for _, entry := range entries {
		op, opErr := bsonutil.FindValueByKey("op", &entry)
		entryNS, nsErr := bsonutil.FindValueByKey("ns", &entry)
		if opErr != nil || nsErr != nil {
			continue
		}
		if op == "insert" && entryNS == ns {
			matches++
		}
	}

	return matches
}

// setProfilingLevel sets the profiling level on db and returns the level that
// was in effect beforehand.
func setProfilingLevel(t *testing.T, db *mongo.Database, level int32) int32 {
	t.Helper()

	var res struct {
		Was int32 `bson:"was"`
	}
	require.NoError(
		t,
		db.RunCommand(context.Background(), bson.D{{"profile", level}}).Decode(&res),
		"can set the profiling level on %#q to %d",
		db.Name(),
		level,
	)

	return res.Was
}

// readBSONFile decodes every document in a .bson file written by mongodump.
func readBSONFile(t *testing.T, path string) []bson.D {
	t.Helper()

	file, err := os.Open(path)
	require.NoError(t, err, "the dump contains %#q", path)
	defer file.Close()

	source := db.NewDecodedBSONSource(db.NewBSONSource(file))
	defer source.Close()

	var docs []bson.D
	for {
		var doc bson.D
		if !source.Next(&doc) {
			break
		}
		docs = append(docs, doc)
	}
	require.NoError(t, source.Err(), "can decode %#q", path)

	return docs
}

// baseDumpOpts returns tool options authenticating as the backup user, the minimum-privilege
// identity for mongodump. Tests that need a different identity build their own with
// testopts.ToolOptions.
func baseDumpOpts(t *testing.T) *options.ToolOptions {
	t.Helper()

	testutil.EnsureBackupUser(t)
	opts, err := testopts.ToolOptions(
		os.Getenv(testopts.URIEnvVar),
		testopts.BackupAuth(),
	)
	require.NoError(t, err)
	return opts
}

// baseRestoreOpts returns tool options authenticating as the restore user, the
// minimum-privilege identity for mongorestore.
func baseRestoreOpts(t *testing.T) *options.ToolOptions {
	t.Helper()

	testutil.EnsureRestoreUser(t)
	opts, err := testopts.ToolOptions(
		os.Getenv(testopts.URIEnvVar),
		testopts.RestoreAuth(),
	)
	require.NoError(t, err)
	return opts
}

// toolOptsForUser returns a copy of the environment's tool options with
// authentication overridden to use the given username and password.
func toolOptsForUser(t *testing.T, username, password string) *options.ToolOptions {
	t.Helper()
	opts, err := testopts.HarnessToolOptions()
	require.NoError(t, err)
	opts.Auth = &options.Auth{
		Username: username,
		Password: password,
		Source:   "admin",
	}
	return opts
}

// toolOptsNoAuth returns a copy of the environment's tool options with
// authentication cleared. Connecting to an auth-required server will fail.
func toolOptsNoAuth(t *testing.T) *options.ToolOptions {
	t.Helper()
	opts, err := testopts.HarnessToolOptions()
	require.NoError(t, err)
	opts.Auth = &options.Auth{}
	return opts
}

// runDump builds and executes a MongoDump with the given tool options and output directory.
// configure is an optional callback to set additional fields before Init is called.
func runDumpFromOptions(
	t *testing.T,
	toolOpts *options.ToolOptions,
	outDir string,
	configure func(*mongodump.MongoDump),
) error {
	t.Helper()
	dump := &mongodump.MongoDump{
		ToolOptions:  toolOpts,
		InputOptions: &mongodump.InputOptions{},
		OutputOptions: &mongodump.OutputOptions{
			Out:                    outDir,
			NumParallelCollections: 1,
		},
	}
	if configure != nil {
		configure(dump)
	}
	if err := dump.Init(); err != nil {
		return err
	}
	return dump.Dump()
}

// runRestore builds and executes a MongoRestore with the given tool options and target directory.
// configure is an optional callback to modify the Options before New is called.
func runRestoreFromOptions(
	t *testing.T,
	toolOpts *options.ToolOptions,
	targetDir string,
	configure func(*Options),
) error {
	t.Helper()
	opts := Options{
		ToolOptions:  toolOpts,
		InputOptions: &InputOptions{},
		NSOptions:    &NSOptions{},
		OutputOptions: &OutputOptions{
			NumInsertionWorkers: 1,
			// When mongorestore is run, these fields end up set to these default values by our flag
			// parsing. But since we're skipping that, we need to set the default manually here.
			TempUsersColl: "tempusers",
			TempRolesColl: "temproles",
		},
		TargetDirectory: targetDir,
	}
	if configure != nil {
		configure(&opts)
	}
	restore, err := New(opts)
	if err != nil {
		return err
	}
	defer restore.Close()
	return restore.Restore().Err
}

// sysUsersWhere counts documents in admin.system.users matching filter.
func sysUsersWhere(t *testing.T, client *mongo.Client, filter bson.D) int64 {
	t.Helper()
	count, err := client.Database("admin").Collection("system.users").
		CountDocuments(context.Background(), filter)
	require.NoError(t, err)
	return count
}

// sysRolesWhere counts documents in admin.system.roles matching filter.
func sysRolesWhere(t *testing.T, client *mongo.Client, filter bson.D) int64 {
	t.Helper()
	count, err := client.Database("admin").Collection("system.roles").
		CountDocuments(context.Background(), filter)
	require.NoError(t, err)
	return count
}

// docCount returns the number of documents in the collection.
func docCount(t *testing.T, coll *mongo.Collection) int64 {
	t.Helper()
	count, err := coll.CountDocuments(context.Background(), bson.D{})
	require.NoError(t, err)
	return count
}

// insertDocsWithIDs inserts count documents whose _ids run from first, and returns
// those _ids.
func insertDocsWithIDs(t *testing.T, coll *mongo.Collection, first, count int) []int {
	t.Helper()

	docs := make([]any, 0, count)
	ids := make([]int, 0, count)
	for i := first; i < first+count; i++ {
		docs = append(docs, bson.D{{"_id", i}})
		ids = append(ids, i)
	}
	_, err := coll.InsertMany(context.Background(), docs)
	require.NoError(t, err, "can insert documents with _ids %d through %d", first, first+count-1)

	return ids
}

// documentIDs returns the _id of every document in the collection, in order.
func documentIDs(t *testing.T, coll *mongo.Collection) []int {
	t.Helper()

	cursor, err := coll.Find(context.Background(), bson.D{})
	require.NoError(t, err, "can read the documents in %#q", coll.Name())

	var docs []struct {
		ID int `bson:"_id"`
	}
	require.NoError(
		t,
		cursor.All(context.Background(), &docs),
		"can decode the documents in %#q",
		coll.Name(),
	)

	ids := make([]int, 0, len(docs))
	for _, doc := range docs {
		ids = append(ids, doc.ID)
	}
	slices.Sort(ids)

	return ids
}

// countIndexes returns the number of indexes on the collection.
func countIndexes(t *testing.T, coll *mongo.Collection) int {
	t.Helper()
	cursor, err := coll.Indexes().List(context.Background())
	require.NoError(t, err, "listing indexes")
	var indexes []bson.D
	require.NoError(t, cursor.All(context.Background(), &indexes), "reading index list")
	return len(indexes)
}

// mustCreateUser runs a createUser command on db, failing the test on error.
func mustCreateUser(t *testing.T, db *mongo.Database, user, password string, roles bson.A) {
	t.Helper()
	require.NoError(t, db.RunCommand(context.Background(), bson.D{
		{Key: "createUser", Value: user},
		{Key: "pwd", Value: password},
		{Key: "roles", Value: roles},
	}).Err(), "createUser %q", user)
}

// mustCreateRole runs a createRole command on db, failing the test on error.
func mustCreateRole(
	t *testing.T,
	db *mongo.Database,
	role string,
	privileges bson.A,
	roles bson.A,
) {
	t.Helper()
	require.NoError(t, db.RunCommand(context.Background(), bson.D{
		{Key: "createRole", Value: role},
		{Key: "privileges", Value: privileges},
		{Key: "roles", Value: roles},
	}).Err(), "createRole %q", role)
}

// silentDropUser drops a user, ignoring errors (e.g. user not found).
func silentDropUser(db *mongo.Database, user string) {
	_ = db.RunCommand(context.Background(), bson.D{{Key: "dropUser", Value: user}}).Err()
}

// silentDropRole drops a role, ignoring errors (e.g. role not found).
func silentDropRole(db *mongo.Database, role string) {
	_ = db.RunCommand(context.Background(), bson.D{{Key: "dropRole", Value: role}}).Err()
}

// privilege returns a BSON document representing a single privilege entry.
func privilege(dbName, collection string, actions bson.A) bson.D {
	return bson.D{
		{Key: "resource", Value: bson.D{
			{Key: "db", Value: dbName},
			{Key: "collection", Value: collection},
		}},
		{Key: "actions", Value: actions},
	}
}

// adminRole returns a bson.D representing a role granted from the admin database.
func adminRole(role string) bson.D {
	return bson.D{{Key: "role", Value: role}, {Key: "db", Value: "admin"}}
}

// dbRole returns a bson.D representing a role granted from a specific database.
func dbRole(role, db string) bson.D {
	return bson.D{{Key: "role", Value: role}, {Key: "db", Value: db}}
}
