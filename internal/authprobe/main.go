// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

// The authprobe command waits until the given cluster accepts the bootstrap user's credentials. The
// mongodb-runner tool creates a user directly on the cluster's replsets, so a mongos in front of
// them does not know about it until its user cache refreshes (about 30 seconds); the first
// connections through the mongos fail authentication until then.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/mongodb-labs/migration-tools/mongotools"
	"go.mongodb.org/mongo-driver/v2/mongo"
	mopt "go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	retryInterval = 2 * time.Second
	deadline      = 90 * time.Second
)

func main() {
	mongotools.SetDriverCompatibility("4.2")

	uri := os.Getenv("TOOLS_TESTING_MONGOD")
	username := os.Getenv("TOOLS_TESTING_AUTH_USERNAME")
	password := os.Getenv("TOOLS_TESTING_AUTH_PASSWORD")
	if uri == "" || username == "" || password == "" {
		fmt.Fprintln(
			os.Stderr,
			"authprobe needs TOOLS_TESTING_MONGOD, TOOLS_TESTING_AUTH_USERNAME, and TOOLS_TESTING_AUTH_PASSWORD",
		)
		os.Exit(1)
	}

	// One deadline bounds every Ping: a mongos that stops responding mid-probe cannot block
	// the probe past the retry limit, because the expired context fails the Ping immediately.
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	for {
		client, err := connect(uri, username, password)
		// Connect only fails up front on problems retrying cannot fix, like a malformed URI
		// or a missing TLS file, so those fail immediately instead of burning the deadline.
		if err != nil {
			fmt.Fprintf(os.Stderr, "authprobe cannot connect as %#q: %v\n", username, err)
			os.Exit(1)
		}

		err = client.Ping(ctx, nil)
		// Disconnect gets a short bound of its own rather than the probe's deadline, which
		// would misreport a Ping that succeeded in the last instant as a failure: the driver
		// ends Ping's implicit session with an endSessions command, so cleanup can still block
		// on an unresponsive mongos. Its result is ignored either way: it says nothing about
		// whether the user is usable, which Ping alone decides.
		disconnectCtx, cancelDisconnect := context.WithTimeout(context.Background(), retryInterval)
		_ = client.Disconnect(disconnectCtx)
		cancelDisconnect()
		if err == nil {
			return
		}
		if ctx.Err() != nil {
			fmt.Fprintf(os.Stderr, "the %#q user never became usable: %v\n", username, err)
			os.Exit(1)
		}
		time.Sleep(retryInterval)
	}
}

func connect(uri, username, password string) (*mongo.Client, error) {
	// A short selection timeout keeps each attempt snappy so the retry loop, not the driver's
	// defaults, decides how long a cluster that is not ready yet takes to give up on.
	return mongo.Connect(
		mopt.Client().
			ApplyURI(uri).
			SetAuth(mopt.Credential{
				Username:   username,
				Password:   password,
				AuthSource: "admin",
			}).
			SetServerSelectionTimeout(retryInterval),
	)
}
