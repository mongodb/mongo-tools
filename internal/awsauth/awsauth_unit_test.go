// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

//go:build unit

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildTestURI(t *testing.T) {
	uri, err := buildTestURI(
		stsCredentials{
			AccessKeyId:     "ASIAEXAMPLEKEY",
			SecretAccessKey: "secret",
			SessionToken:    "token+with/reserved",
		},
		"mongodb://bob:pwd123@127.0.0.1:27017/?authSource=admin",
	)
	require.NoError(t, err, "a runner URI with credentials and options builds a test URI")

	assert.Equal(
		t,
		"mongodb://ASIAEXAMPLEKEY:secret@127.0.0.1:27017/"+
			"?authMechanism=MONGODB-AWS"+
			"&authMechanismProperties=AWS_SESSION_TOKEN:token%2Bwith%2Freserved",
		uri,
		"the test URI carries only the role's credentials over the cluster's host:port",
	)
}
