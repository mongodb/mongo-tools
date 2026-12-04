// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscredentials "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

const (
	// stsRegion is the region the global STS endpoint serves. The repo already
	// depends on the AWS SDK for its release S3 uploads, so the STS client it
	// provides is the cheapest way to make this one call - it signs the
	// request itself, the way the boto3 script this replaces let boto3 sign.
	stsRegion = "us-east-1"

	// roleDurationSeconds matches the fifteen minutes the boto3 script asked
	// for: long enough for a test task, short enough to limit the blast radius
	// of the credentials.
	roleDurationSeconds = 900

	stsTimeout = 30 * time.Second
)

// stsCredentials is what an AssumeRole response hands back: the key pair and
// session token that authenticate as the role until Expiration.
type stsCredentials struct {
	AccessKeyId     string
	SecretAccessKey string
	SessionToken    string
	Expiration      string
}

// assumeRole exchanges the long-lived Evergreen credentials for
// roleDurationSeconds of the configured role, the way the boto3 script this
// replaces did.
func assumeRole(ctx context.Context, cfg setupConfig) (stsCredentials, error) {
	sessionName, err := randomSessionName()
	if err != nil {
		return stsCredentials{}, err
	}

	client := sts.New(sts.Options{
		Region: stsRegion,
		Credentials: aws.NewCredentialsCache(
			awscredentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretKey, ""),
		),
	})

	out, err := client.AssumeRole(ctx, &sts.AssumeRoleInput{
		RoleArn:         aws.String(cfg.RoleArn),
		RoleSessionName: aws.String(sessionName),
		DurationSeconds: aws.Int32(roleDurationSeconds),
	})
	if err != nil {
		return stsCredentials{}, fmt.Errorf("can assume %#q through STS: %w", cfg.RoleArn, err)
	}

	return stsCredentials{
		AccessKeyId:     aws.ToString(out.Credentials.AccessKeyId),
		SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
		SessionToken:    aws.ToString(out.Credentials.SessionToken),
		Expiration:      out.Credentials.Expiration.Format(time.RFC3339),
	}, nil
}

// randomSessionName picks the RoleSessionName, which only has to be unique
// among this account's active sessions. Randomness is enough, and hex is
// within the characters the name allows.
func randomSessionName() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("can choose a role session name: %w", err)
	}

	return hex.EncodeToString(raw), nil
}
