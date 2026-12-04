// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

//go:build unit

package mongorestore

import (
	"fmt"
	"slices"
	"testing"

	"github.com/mongodb/mongo-tools/common/db"
	"github.com/mongodb/mongo-tools/common/idx"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func Test_removeDefaultIdIndex(t *testing.T) {
	cases := []struct {
		Label            string
		Input            []*idx.IndexDocument
		DefaultIdIndexAt int
	}{
		{
			Label: "single legacy index",
			Input: []*idx.IndexDocument{
				{
					Key: bson.D{{"_id", ""}},
				},
			},
			DefaultIdIndexAt: 0,
		},
		{
			Label: "_id index plus hashed",
			Input: []*idx.IndexDocument{
				{
					Key: bson.D{{"_id", "hashed"}},
				},
				{
					Key: bson.D{{"_id", int32(1)}},
				},
			},
			DefaultIdIndexAt: 1,
		},
		{
			Label: "_id index plus hashed (int(1))",
			Input: []*idx.IndexDocument{
				{
					Key: bson.D{{"_id", "hashed"}},
				},
				{
					Key: bson.D{{"_id", 1}},
				},
			},
			DefaultIdIndexAt: 1,
		},
		{
			Label: "_id index plus 2dsphere (int(1))",
			Input: []*idx.IndexDocument{
				{
					Key: bson.D{{"_id", "2dsphere"}},
				},
				{
					Key: bson.D{{"_id", 1}},
				},
			},
			DefaultIdIndexAt: 1,
		},
	}

	for _, curCase := range cases {
		Convey(
			fmt.Sprintf(
				"Verifying that default _id indexes are removed when needed: %s",
				curCase.Label,
			),
			t,
			func() {
				expect := slices.Clone(curCase.Input)
				if curCase.DefaultIdIndexAt >= 0 {
					expect = slices.Delete(
						expect,
						curCase.DefaultIdIndexAt,
						1+curCase.DefaultIdIndexAt,
					)
				}

				got, err := removeDefaultIdIndex(slices.Clone(curCase.Input))
				So(err, ShouldBeNil)
				So(got, ShouldEqual, expect)
			},
		)
	}
}

func Test_convertLegacyIndexes(t *testing.T) {
	cases := []struct {
		Label     string
		Server    db.Version
		Indexes   []*idx.IndexDocument
		WantNames []string
	}{
		{
			Label:  "legacy spellings of the same key collapse to the first index",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", ""}},
					Options: bson.M{"name": "foo_", "v": int32(1)},
				},
				{
					Key:     bson.D{{"foo", 1.0}},
					Options: bson.M{"name": "foo_1.0", "v": int32(1)},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(1)},
				},
			},
			WantNames: []string{"foo_"},
		},
		{
			Label:  "same-key indexes differing in unique are both kept",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", ""}},
					Options: bson.M{"name": "foo_unique", "v": int32(1), "unique": true},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(1)},
				},
			},
			WantNames: []string{"foo_unique", "foo_1"},
		},
		{
			Label:  "same-key indexes where unique is explicitly false collapse to one",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_no_unique", "v": int32(1), "unique": false},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(1)},
				},
			},
			WantNames: []string{"foo_no_unique"},
		},
		{
			Label:  "same-key indexes where sparse is explicitly false collapse to one",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_no_sparse", "v": int32(1), "sparse": false},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(1)},
				},
			},
			WantNames: []string{"foo_no_sparse"},
		},
		{
			Label:  "same-key indexes where hidden is explicitly false collapse to one",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_no_hidden", "v": int32(2), "hidden": false},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(2)},
				},
			},
			WantNames: []string{"foo_no_hidden"},
		},
		{
			Label:  "same-key indexes where prepareUnique is explicitly false collapse to one",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name":          "foo_no_prepare",
						"v":             int32(2),
						"prepareUnique": false,
					},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(2)},
				},
			},
			WantNames: []string{"foo_no_prepare"},
		},
		{
			Label:  "same-key indexes differing in hidden are both kept",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_hidden", "v": int32(2), "hidden": true},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(2)},
				},
			},
			WantNames: []string{"foo_hidden", "foo_1"},
		},
		{
			Label:  "same-key indexes differing in expireAfterSeconds are both kept",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name":               "foo_ttl",
						"v":                  int32(1),
						"expireAfterSeconds": int32(60),
					},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(1)},
				},
			},
			WantNames: []string{"foo_ttl", "foo_1"},
		},
		{
			Label: "same-key indexes whose expireAfterSeconds is the same number in different " +
				"numeric types collapse to one",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name":               "foo_ttl",
						"v":                  int32(1),
						"expireAfterSeconds": int32(60),
					},
				},
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name":               "foo_ttl_long",
						"v":                  int32(1),
						"expireAfterSeconds": int64(60),
					},
				},
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name":               "foo_ttl_double",
						"v":                  int32(1),
						"expireAfterSeconds": float64(60),
					},
				},
			},
			WantNames: []string{"foo_ttl"},
		},
		{
			Label:  "same-key indexes whose expireAfterSeconds numbers differ stay both kept",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name":               "foo_ttl",
						"v":                  int32(1),
						"expireAfterSeconds": int32(60),
					},
				},
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name":               "foo_ttl_61",
						"v":                  int32(1),
						"expireAfterSeconds": float64(61),
					},
				},
			},
			WantNames: []string{"foo_ttl", "foo_ttl_61"},
		},
		{
			Label:  "same-key indexes whose expireAfterSeconds is a decimal128 stay both kept",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name":               "foo_ttl_dec",
						"v":                  int32(1),
						"expireAfterSeconds": decimal128(t, "1E+3"),
					},
				},
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name":               "foo_ttl_1",
						"v":                  int32(1),
						"expireAfterSeconds": int32(1),
					},
				},
			},
			WantNames: []string{"foo_ttl_dec", "foo_ttl_1"},
		},
		{
			Label: "same-key 2dsphere indexes whose inferred and explicit 2dsphereIndexVersion " +
				"is 1 in different types collapse to one",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key: bson.D{{"loc", "2dsphere"}},
					Options: bson.M{
						"name":                 "loc_2dsphere",
						"v":                    int32(2),
						"2dsphereIndexVersion": int(1),
					},
				},
				{
					Key: bson.D{{"loc", "2dsphere"}},
					Options: bson.M{
						"name":                 "loc_2dsphere_explicit",
						"v":                    int32(2),
						"2dsphereIndexVersion": int32(1),
					},
				},
			},
			WantNames: []string{"loc_2dsphere"},
		},
		{
			Label:  "same-key indexes differing in collation are both kept",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name":      "foo_en",
						"v":         int32(2),
						"collation": bson.D{{"locale", "en"}},
					},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(2)},
				},
			},
			WantNames: []string{"foo_en", "foo_1"},
		},
		{
			Label:  "same-key indexes whose collations differ only in field order collapse to one",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name": "foo_en",
						"v":    int32(2),
						"collation": bson.D{
							{Key: "locale", Value: "en"},
							{Key: "strength", Value: int32(2)},
						},
					},
				},
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name": "foo_en_reordered",
						"v":    int32(2),
						"collation": bson.D{
							{Key: "strength", Value: int32(2)},
							{Key: "locale", Value: "en"},
						},
					},
				},
			},
			WantNames: []string{"foo_en"},
		},
		{
			Label: "same-key indexes whose wildcardProjections differ only in field order " +
				"collapse to one",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key: bson.D{{Key: "$**", Value: int32(1)}},
					Options: bson.M{
						"name": "wc_all",
						"v":    int32(2),
						"wildcardProjection": bson.D{
							{Key: "a", Value: int32(1)},
							{Key: "b", Value: int32(1)},
						},
					},
				},
				{
					Key: bson.D{{Key: "$**", Value: int32(1)}},
					Options: bson.M{
						"name": "wc_all_reordered",
						"v":    int32(2),
						"wildcardProjection": bson.D{
							{Key: "b", Value: int32(1)},
							{Key: "a", Value: int32(1)},
						},
					},
				},
			},
			WantNames: []string{"wc_all"},
		},
		{
			Label:  "same-key indexes whose wildcardProjections differ are both kept",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key: bson.D{{Key: "$**", Value: int32(1)}},
					Options: bson.M{
						"name": "wc_ab",
						"v":    int32(2),
						"wildcardProjection": bson.D{
							{Key: "a", Value: int32(1)},
							{Key: "b", Value: int32(1)},
						},
					},
				},
				{
					Key: bson.D{{Key: "$**", Value: int32(1)}},
					Options: bson.M{
						"name":               "wc_a",
						"v":                  int32(2),
						"wildcardProjection": bson.D{{Key: "a", Value: int32(1)}},
					},
				},
			},
			WantNames: []string{"wc_ab", "wc_a"},
		},
		{
			Label:  "same-key indexes differing in partialFilterExpression are both kept",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:                     bson.D{{"foo", int32(1)}},
					Options:                 bson.M{"name": "foo_partial", "v": int32(2)},
					PartialFilterExpression: &bson.D{{Key: "x", Value: int32(1)}},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(2)},
				},
			},
			WantNames: []string{"foo_partial", "foo_1"},
		},
		{
			Label: "same-key indexes whose partialFilterExpressions differ only in top-level " +
				"field order collapse to one",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_partial", "v": int32(2)},
					PartialFilterExpression: &bson.D{
						{Key: "y", Value: "z"},
						{Key: "x", Value: bson.D{{Key: "$gt", Value: int32(1)}}},
					},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_partial_reordered", "v": int32(2)},
					PartialFilterExpression: &bson.D{
						{Key: "x", Value: bson.D{{Key: "$gt", Value: int32(1)}}},
						{Key: "y", Value: "z"},
					},
				},
			},
			WantNames: []string{"foo_partial"},
		},
		{
			Label: "same-key indexes whose partialFilterExpressions differ in nested document " +
				"field order are both kept",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_eq_ab", "v": int32(2)},
					PartialFilterExpression: &bson.D{
						{
							Key: "obj",
							Value: bson.D{
								{
									Key: "$eq",
									Value: bson.D{
										{Key: "a", Value: int32(1)},
										{Key: "b", Value: int32(2)},
									},
								},
							},
						},
					},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_eq_ba", "v": int32(2)},
					PartialFilterExpression: &bson.D{
						{
							Key: "obj",
							Value: bson.D{
								{
									Key: "$eq",
									Value: bson.D{
										{Key: "b", Value: int32(2)},
										{Key: "a", Value: int32(1)},
									},
								},
							},
						},
					},
				},
			},
			WantNames: []string{"foo_eq_ab", "foo_eq_ba"},
		},
		{
			Label:  "differences limited to name, ns, v, and background collapse to one",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key: bson.D{{"foo", int32(1)}},
					Options: bson.M{
						"name":   "foo_1",
						"ns":     "db.coll",
						"v":      int32(1),
						"unique": true,
					},
				},
				{
					Key: bson.D{{"foo", 1.0}},
					Options: bson.M{
						"name":       "foo_1_b",
						"ns":         "db.other",
						"v":          int32(2),
						"background": true,
						"unique":     true,
					},
				},
			},
			WantNames: []string{"foo_1"},
		},
		{
			Label:  "same-key indexes differing only in the legacy safe option collapse to one",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", ""}},
					Options: bson.M{"name": "foo_safe", "v": int32(1), "safe": true},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(1)},
				},
			},
			WantNames: []string{"foo_safe"},
		},
		{
			Label:  "same-key indexes differing only in the legacy dropDups option collapse to one",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", ""}},
					Options: bson.M{"name": "foo_drop_dups", "v": int32(1), "dropDups": true},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(1)},
				},
			},
			WantNames: []string{"foo_drop_dups"},
		},
		{
			Label:  "different key patterns are both kept",
			Server: db.Version{5, 0, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(1)},
				},
				{
					Key:     bson.D{{"bar", int32(1)}},
					Options: bson.M{"name": "bar_1", "v": int32(1)},
				},
			},
			WantNames: []string{"foo_1", "bar_1"},
		},
		{
			Label:  "on pre-5.0 servers legacy spellings still collapse to the first index",
			Server: db.Version{4, 4, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", ""}},
					Options: bson.M{"name": "foo_", "v": int32(1)},
				},
				{
					Key:     bson.D{{"foo", 1.0}},
					Options: bson.M{"name": "foo_1.0", "v": int32(1)},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(1)},
				},
			},
			WantNames: []string{"foo_"},
		},
		{
			Label:  "on pre-5.0 servers same-key indexes differing in unique also collapse to one",
			Server: db.Version{4, 4, 0},
			Indexes: []*idx.IndexDocument{
				{
					Key:     bson.D{{"foo", ""}},
					Options: bson.M{"name": "foo_unique", "v": int32(1), "unique": true},
				},
				{
					Key:     bson.D{{"foo", int32(1)}},
					Options: bson.M{"name": "foo_1", "v": int32(1)},
				},
			},
			WantNames: []string{"foo_unique"},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.Label, func(t *testing.T) {
			restore := &MongoRestore{serverVersion: testCase.Server}

			got := restore.convertLegacyIndexes(testCase.Indexes, "db.coll")

			var gotNames []string
			for _, index := range got {
				name, isString := index.Options["name"].(string)
				require.True(t, isString, "the index %v should have a string name", index)
				gotNames = append(gotNames, name)
			}

			assert.Equal(
				t,
				testCase.WantNames,
				gotNames,
				"which indexes --convertLegacyIndexes keeps after legacy key conversion",
			)
		})
	}
}

// decimal128 parses s so a table case can carry a decimal128 option value. A decimal128 is never
// a legal value for the numeric index options, so the cases that use it pin that the dedup
// leaves it alone instead of comparing it as a number.
func decimal128(t *testing.T, s string) bson.Decimal128 {
	t.Helper()
	value, err := bson.ParseDecimal128(s)
	require.NoError(t, err, "parsing %q as a decimal128", s)
	return value
}
