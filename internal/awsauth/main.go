// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

// The awsauth command sets up what the awsauth-tagged tests need on the test
// cluster: it assumes the Evergreen role through STS, creates the $external
// user that the role's credentials authenticate as, and writes the MONGODB-AWS
// URI the tests connect with to common/testdata/lib/MONGOD_URI. The long-lived
// key pair and the role to assume come from common/testdata/lib/
// aws_e2e_setup.json, which add-aws-auth-variables-to-file.sh writes from
// Evergreen expansions, and the cluster comes from TOOLS_TESTING_MONGOD, whose
// bootstrap user the command connects as to create the $external user.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/mongodb-labs/migration-tools/mongotools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	mopt "go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	setupFile = "common/testdata/lib/aws_e2e_setup.json"
	uriFile   = "common/testdata/lib/MONGOD_URI"

	// assumedRolePrincipal is the $external user the tests authenticate as:
	// the principal ARN AWS assigns the role's short-lived credentials, which
	// the server matches by pattern.
	assumedRolePrincipal = "arn:aws:sts::557821124784:assumed-role/authtest_user_assume_role/*"

	awsTestDB = "aws_test_db"

	serverDeadline = 90 * time.Second
)

// setupConfig is the aws_e2e_setup.json content: the long-lived key pair and
// the role the test credentials are assumed from. The field names are the
// Evergreen expansion names, which predate this command and its reader.
type setupConfig struct {
	AccessKeyID string `json:"iam_auth_assume_aws_account"`
	SecretKey   string `json:"iam_auth_assume_aws_secret_access_key"`
	RoleArn     string `json:"iam_auth_assume_role_name"`
}

func main() {
	mongotools.SetDriverCompatibility("4.2")

	cfg, err := readSetupConfig()
	if err != nil {
		fail(err)
	}

	clusterURI := os.Getenv("TOOLS_TESTING_MONGOD")
	if clusterURI == "" {
		fail(fmt.Errorf("awsauth needs TOOLS_TESTING_MONGOD, the cluster the runner started"))
	}
	bootstrapUser := os.Getenv("TOOLS_TESTING_AUTH_USERNAME")
	bootstrapPassword := os.Getenv("TOOLS_TESTING_AUTH_PASSWORD")
	if bootstrapUser == "" || bootstrapPassword == "" {
		fail(fmt.Errorf(
			"awsauth needs TOOLS_TESTING_AUTH_USERNAME and TOOLS_TESTING_AUTH_PASSWORD," +
				" the cluster's bootstrap user",
		))
	}

	assumeCtx, cancelAssume := context.WithTimeout(context.Background(), stsTimeout)
	defer cancelAssume()
	creds, err := assumeRole(assumeCtx, cfg)
	if err != nil {
		fail(err)
	}
	fmt.Println("assumed the role until", creds.Expiration)

	ctx, cancel := context.WithTimeout(context.Background(), serverDeadline)
	defer cancel()

	if err := createExternalUser(ctx, clusterURI, bootstrapUser, bootstrapPassword); err != nil {
		fail(err)
	}

	testURI, err := buildTestURI(creds, clusterURI)
	if err != nil {
		fail(err)
	}
	if err := writeURIFile(testURI); err != nil {
		fail(err)
	}

	// The verification connects with the URI the tests will use, so a setup
	// that produces a URI nothing can authenticate with fails here, once,
	// instead of in every test.
	if err := verifyTestURI(ctx, testURI); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "awsauth:", err)
	os.Exit(1)
}

func readSetupConfig() (setupConfig, error) {
	contents, err := os.ReadFile(setupFile)
	if err != nil {
		return setupConfig{}, fmt.Errorf(
			"can read %s, which add-aws-auth-variables-to-file.sh writes: %w", setupFile, err,
		)
	}

	var cfg setupConfig
	if err := json.Unmarshal(contents, &cfg); err != nil {
		return setupConfig{}, fmt.Errorf("can parse %s: %w", setupFile, err)
	}

	if cfg.AccessKeyID == "" || cfg.SecretKey == "" || cfg.RoleArn == "" {
		return setupConfig{}, fmt.Errorf("%s is missing a key pair or a role", setupFile)
	}

	return cfg, nil
}

// createExternalUser connects as the cluster's bootstrap user, whose
// credentials the runner exports alongside the URI, and creates the $external
// user that the role's credentials authenticate as. The user gets read on the
// one database the tests use and nothing else.
func createExternalUser(
	ctx context.Context, clusterURI, username, password string,
) error {
	client, err := mongo.Connect(mopt.Client().
		ApplyURI(clusterURI).
		SetAuth(mopt.Credential{
			Username:   username,
			Password:   password,
			AuthSource: "admin",
		}))
	if err != nil {
		return fmt.Errorf("can connect as the cluster's bootstrap user: %w", err)
	}
	defer disconnect(client)

	if err := client.Ping(ctx, nil); err != nil {
		return fmt.Errorf("can reach the cluster as its bootstrap user: %w", err)
	}

	err = client.Database("$external").RunCommand(ctx, bson.D{
		{"createUser", assumedRolePrincipal},
		{"roles", bson.A{bson.D{{"role", "read"}, {"db", awsTestDB}}}},
	}).Err()
	if err != nil {
		return fmt.Errorf("can create %#q as the $external user: %w", assumedRolePrincipal, err)
	}

	return nil
}

// buildTestURI builds the URI the tests connect with: the role's credentials
// as the user, over the cluster's host:port. The URI the runner hands out
// carries the bootstrap user's credentials and the replica set's options,
// neither of which applies, so only its host:port is kept.
func buildTestURI(creds stsCredentials, clusterURI string) (string, error) {
	parsed, err := url.Parse(clusterURI)
	if err != nil {
		return "", fmt.Errorf("can parse TOOLS_TESTING_MONGOD: %w", err)
	}

	return "mongodb://" +
		url.QueryEscape(creds.AccessKeyId) + ":" + url.QueryEscape(creds.SecretAccessKey) +
		"@" + parsed.Host + "/" +
		"?authMechanism=MONGODB-AWS" +
		"&authMechanismProperties=AWS_SESSION_TOKEN:" + url.QueryEscape(creds.SessionToken), nil
}

// writeURIFile writes the test URI. The file's contents are passed verbatim to
// the tools' --uri flag by the tests, so there is no trailing newline.
func writeURIFile(uri string) error {
	if err := os.MkdirAll(filepath.Dir(uriFile), 0o755); err != nil {
		return fmt.Errorf("can create the directory for %s: %w", uriFile, err)
	}

	// #nosec G703 -- uriFile is a constant path inside this repo, not caller input
	if err := os.WriteFile(uriFile, []byte(uri), 0o600); err != nil {
		return fmt.Errorf("can write %s: %w", uriFile, err)
	}

	return nil
}

func verifyTestURI(ctx context.Context, uri string) error {
	client, err := mongo.Connect(mopt.Client().ApplyURI(uri))
	if err != nil {
		return fmt.Errorf("can connect as the assumed role: %w", err)
	}
	defer disconnect(client)

	if err := client.Ping(ctx, nil); err != nil {
		return fmt.Errorf("can authenticate as the assumed role: %w", err)
	}

	return nil
}

func disconnect(client *mongo.Client) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_ = client.Disconnect(ctx)
}
