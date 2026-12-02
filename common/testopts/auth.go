// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

package testopts

import (
	"os"

	"github.com/mongodb/mongo-tools/common/options"
	"github.com/mongodb/mongo-tools/common/testtype"
)

var (
	UserAdmin              = "uAdmin"
	UserAdminPassword      = "password"
	CreatedUserNameEnv     = "TOOLS_TESTING_AUTH_USERNAME"
	CreatedUserPasswordEnv = "TOOLS_TESTING_AUTH_PASSWORD"
)

// The users the tools under test authenticate as in auth runs: one per tool, holding exactly
// the role the documentation prescribes as sufficient for it - backup for mongodump, restore
// for mongorestore - so a dump run never holds restore privileges and the other way around.
// Each password differs from its username so that reversed credentials fail authentication
// rather than silently succeeding. The values are mirrored in common/testutil, which creates
// these users, and are deliberately not configurable so the two cannot drift apart.
const (
	BackupUsername  = "backup"
	BackupPassword  = "backup-password"
	RestoreUsername = "restore"
	RestorePassword = "restore-password"
)

// The user that tests running `mongorestore --oplogReplay` authenticate as, and its password.
// The documentation prescribes a user-defined role with anyAction on anyResource as the minimum
// for oplog replay; testutil.EnsureOplogReplayUser grants this user exactly that role.
const (
	OplogReplayUsername = "oplogreplay"
	OplogReplayPassword = "oplogreplay-password"
)

// HarnessAuth returns the credentials of the harness user, the identity test setup and
// assertions connect as. Callers running a tool under test choose a different identity through
// ToolOptions and ToolCLIArgs.
func HarnessAuth() options.Auth {
	if testtype.HasTestType(testtype.AuthTestType) {
		return options.Auth{
			Username: os.Getenv(CreatedUserNameEnv),
			Password: os.Getenv(CreatedUserPasswordEnv),
			Source:   "admin",
		}
	}

	return options.Auth{}
}

// AuthArgs returns the command-line flags for the given credentials, for the suites that build
// a tool's arguments by hand.
func AuthArgs(auth options.Auth) []string {
	if !auth.IsSet() {
		return nil
	}

	return []string{
		"--username", auth.Username,
		"--password", auth.Password,
		"--authenticationDatabase", auth.Source,
	}
}

// BackupAuth returns the credentials mongodump runs authenticate as: the backup user, the
// minimum-privilege identity for mongodump. Test setup and assertions use HarnessAuth instead.
func BackupAuth() options.Auth {
	return constantUserAuth(BackupUsername, BackupPassword)
}

// RestoreAuth returns the credentials mongorestore runs authenticate as: the restore user, the
// minimum-privilege identity for mongorestore. Test setup and assertions use HarnessAuth
// instead.
func RestoreAuth() options.Auth {
	return constantUserAuth(RestoreUsername, RestorePassword)
}

// OplogReplayAuth returns the credentials for the user that tests running
// `mongorestore --oplogReplay` authenticate as: the anyAction-on-anyResource role the
// documentation prescribes, and nothing else.
func OplogReplayAuth() options.Auth {
	return constantUserAuth(OplogReplayUsername, OplogReplayPassword)
}

func constantUserAuth(username, password string) options.Auth {
	if testtype.HasTestType(testtype.AuthTestType) {
		return options.Auth{
			Username: username,
			Password: password,
			Source:   "admin",
		}
	}

	return options.Auth{}
}
