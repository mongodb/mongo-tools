// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

//go:build unit

package mongorestore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc64"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mongodb/mongo-tools/common/archive"
	"github.com/mongodb/mongo-tools/common/db"
	"github.com/mongodb/mongo-tools/common/intents"
	"github.com/mongodb/mongo-tools/common/log"
	"github.com/mongodb/mongo-tools/common/options"
	"github.com/mongodb/mongo-tools/common/util"
	"github.com/mongodb/mongo-tools/common/wcwrapper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// repeatingPosReader streams copies of a pre-built BSON chunk until totalBytes have been read,
// tracking position with an atomic counter like realBSONFile / RegularCollectionReceiver.
type repeatingPosReader struct {
	chunk     []byte
	offset    int
	remaining int64
	pos       atomic.Int64
}

func newRepeatingPosReader(chunk []byte, repeats int) *repeatingPosReader {
	return &repeatingPosReader{
		chunk:     chunk,
		remaining: int64(len(chunk)) * int64(repeats),
	}
}

func (r *repeatingPosReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	want := len(p)
	if int64(want) > r.remaining {
		want = int(r.remaining)
	}
	written := 0
	for written < want {
		n := copy(p[written:want], r.chunk[r.offset:])
		written += n
		r.offset += n
		if r.offset == len(r.chunk) {
			r.offset = 0
		}
	}
	r.remaining -= int64(written)
	r.pos.Add(int64(written))
	return written, nil
}

func (r *repeatingPosReader) Pos() int64 {
	return r.pos.Load()
}

func (r *repeatingPosReader) Close() error {
	return nil
}

// bytesPosReader wraps a single byte slice as a PosReader.
type bytesPosReader struct {
	data []byte
	off  int
	pos  atomic.Int64
}

func newBytesPosReader(data []byte) *bytesPosReader {
	return &bytesPosReader{data: data}
}

func (r *bytesPosReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	r.pos.Add(int64(n))
	return n, nil
}

func (r *bytesPosReader) Pos() int64 {
	return r.pos.Load()
}

func (r *bytesPosReader) Close() error {
	return nil
}

// fakeBulkInserter mirrors db.BufferedBulkInserter's buffering and flush contract
// without requiring a live mongod server.
type fakeBulkInserter struct {
	docLimit           int
	byteLimit          int
	canDoZeroTimestamp bool
	docs               [][]byte
	byteCount          int
	onFlush            func(docs [][]byte) (*mongo.BulkWriteResult, error)
}

func newFakeBulkInserter(
	docLimit int,
	canDoZeroTimestamp bool,
	onFlush func(docs [][]byte) (*mongo.BulkWriteResult, error),
) *fakeBulkInserter {
	return &fakeBulkInserter{
		docLimit:           docLimit,
		byteLimit:          db.MAX_MESSAGE_SIZE_BYTES - 1024*1024,
		canDoZeroTimestamp: canDoZeroTimestamp,
		docs:               make([][]byte, 0, max(docLimit, 1)),
		onFlush:            onFlush,
	}
}

func (f *fakeBulkInserter) CanDoZeroTimestamp() bool {
	return f.canDoZeroTimestamp
}

func (f *fakeBulkInserter) InsertRaw(
	ctx context.Context,
	rawBytes []byte,
) (*mongo.BulkWriteResult, error) {
	var (
		res *mongo.BulkWriteResult
		err error
	)
	if len(f.docs) > 0 && f.byteCount+len(rawBytes) >= f.byteLimit {
		res, err = f.TryFlush(ctx)
		f.ResetBulk()
		if err != nil {
			return res, err
		}
	}
	f.docs = append(f.docs, rawBytes)
	f.byteCount += len(rawBytes)
	if len(f.docs) >= f.docLimit {
		res, err = f.TryFlush(ctx)
		f.ResetBulk()
		return res, err
	}
	return res, err
}

func (f *fakeBulkInserter) TryFlush(_ context.Context) (*mongo.BulkWriteResult, error) {
	if len(f.docs) == 0 {
		return nil, nil
	}
	return f.onFlush(f.docs)
}

func (f *fakeBulkInserter) ResetBulk() {
	f.docs = f.docs[:0]
	f.byteCount = 0
}

// buildSizedBSONDoc builds a valid BSON document with exact serialized length targetBytes.
func buildSizedBSONDoc(tb testing.TB, id int64, targetBytes int) []byte {
	tb.Helper()
	baseDoc := bson.D{
		{"_id", id},
		{"sym", "MSFT"},
		{"px", 123.45},
		{"qty", int32(100)},
		{"ts", time.Unix(1700000000, 0).UTC()},
		{"pad", ""},
	}
	base, err := bson.Marshal(baseDoc)
	require.NoError(tb, err)
	require.GreaterOrEqual(tb, targetBytes, len(base), "targetBytes too small for template doc")

	padLen := targetBytes - len(base)
	doc := bson.D{
		{"_id", id},
		{"sym", "MSFT"},
		{"px", 123.45},
		{"qty", int32(100)},
		{"ts", time.Unix(1700000000, 0).UTC()},
		{"pad", strings.Repeat("x", padLen)},
	}
	raw, err := bson.Marshal(doc)
	require.NoError(tb, err)
	require.Equal(tb, targetBytes, len(raw))
	return raw
}

func newTestMongoRestore(workers, batchSize int) *MongoRestore {
	return &MongoRestore{
		ToolOptions: &options.ToolOptions{
			WriteConcern: wcwrapper.Majority(),
		},
		InputOptions: &InputOptions{},
		OutputOptions: &OutputOptions{
			NumInsertionWorkers: workers,
			BulkBufferSize:      batchSize,
		},
		serverVersion: db.Version{8, 0, 0},
	}
}

func TestRestoreCollectionDataIntegrity(t *testing.T) {
	const numDocs = 5321 // multiple batches + partial batch across 8 workers
	expected := make(map[int64][]byte, numDocs)
	var stream bytes.Buffer
	for i := range int64(numDocs) {
		raw := buildSizedBSONDoc(t, i, 184)
		expected[i] = raw
		stream.Write(raw)
	}

	restore := newTestMongoRestore(8, 100)
	reader := newBytesPosReader(stream.Bytes())
	bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

	var mu sync.Mutex
	seen := make(map[int64][]byte, numDocs)

	res := restore.restoreCollection(
		"testdb",
		"testcoll",
		bsonSource,
		reader,
		int64(stream.Len()),
		func(docLimit int) bulkInserter {
			return newFakeBulkInserter(
				docLimit,
				true,
				func(docs [][]byte) (*mongo.BulkWriteResult, error) {
					// Copy every document's bytes during flush (simulating driver wire serialization
					// while holding the batch) to detect any premature slab reuse under -race.
					batchCopies := make([][]byte, len(docs))
					for i, d := range docs {
						cp := make([]byte, len(d))
						copy(cp, d)
						batchCopies[i] = cp
					}
					mu.Lock()
					for _, cp := range batchCopies {
						idVal := bson.Raw(cp).Lookup("_id")
						id, ok := idVal.Int64OK()
						if !ok {
							mu.Unlock()
							return nil, errors.New("corrupt _id in restored doc")
						}
						seen[id] = cp
					}
					mu.Unlock()
					return &mongo.BulkWriteResult{InsertedCount: int64(len(docs))}, nil
				},
			)
		},
		nil,
		nil,
	)

	require.NoError(t, res.Err)
	assert.EqualValues(t, numDocs, res.Successes)
	assert.EqualValues(t, 0, res.Failures)
	require.Len(t, seen, numDocs)
	for id, want := range expected {
		assert.Equal(t, want, seen[id], "document %d bytes preserved verbatim", id)
	}
}

func TestRestoreCollectionMaintainInsertionOrder(t *testing.T) {
	const numDocs = 257
	var stream bytes.Buffer
	for i := range int64(numDocs) {
		stream.Write(buildSizedBSONDoc(t, i, 125))
	}

	restore := newTestMongoRestore(1, 50)
	restore.OutputOptions.MaintainInsertionOrder = true
	restore.OutputOptions.StopOnError = true

	reader := newBytesPosReader(stream.Bytes())
	bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

	var gotIDs []int64
	res := restore.restoreCollection(
		"testdb",
		"ordered",
		bsonSource,
		reader,
		int64(stream.Len()),
		func(docLimit int) bulkInserter {
			return newFakeBulkInserter(
				docLimit,
				true,
				func(docs [][]byte) (*mongo.BulkWriteResult, error) {
					for _, d := range docs {
						gotIDs = append(gotIDs, bson.Raw(d).Lookup("_id").Int64())
					}
					return &mongo.BulkWriteResult{InsertedCount: int64(len(docs))}, nil
				},
			)
		},
		nil,
		nil,
	)

	require.NoError(t, res.Err)
	assert.EqualValues(t, numDocs, res.Successes)
	require.Len(t, gotIDs, numDocs)
	for i := range int64(numDocs) {
		assert.Equal(t, i, gotIDs[i], "insertion order preserved at index %d", i)
	}
}

func TestRestoreCollectionBatchSizesAndEmpty(t *testing.T) {
	for _, tc := range []struct {
		name      string
		numDocs   int
		batchSize int
	}{
		{"empty", 0, 1000},
		{"batch_1", 25, 1},
		{"batch_7_partial", 50, 7},
		{"batch_larger_than_input", 50, 51},
		{"exact_multiple", 100, 25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stream bytes.Buffer
			for i := range int64(tc.numDocs) {
				stream.Write(buildSizedBSONDoc(t, i, 125))
			}

			restore := newTestMongoRestore(4, tc.batchSize)
			reader := newBytesPosReader(stream.Bytes())
			bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

			var maxFlushLen atomic.Int64
			res := restore.restoreCollection(
				"testdb",
				tc.name,
				bsonSource,
				reader,
				int64(stream.Len()),
				func(docLimit int) bulkInserter {
					return newFakeBulkInserter(
						docLimit,
						true,
						func(docs [][]byte) (*mongo.BulkWriteResult, error) {
							n := int64(len(docs))
							for {
								prev := maxFlushLen.Load()
								if n <= prev || maxFlushLen.CompareAndSwap(prev, n) {
									break
								}
							}
							return &mongo.BulkWriteResult{InsertedCount: n}, nil
						},
					)
				},
				nil,
				nil,
			)

			require.NoError(t, res.Err)
			assert.EqualValues(t, tc.numDocs, res.Successes)
			assert.LessOrEqual(t, maxFlushLen.Load(), int64(tc.batchSize))
		})
	}
}

func TestRestoreCollectionByteLimitSplit(t *testing.T) {
	// Three 16 MiB-ish docs exceed MAX_MESSAGE_SIZE_BYTES - 1 MiB (~44.8 MiB),
	// so they must split into two flushes (2 docs + 1 doc) even though batchSize is 1000.
	const docSize = 15 * 1024 * 1024
	const numDocs = 4

	payload := strings.Repeat("a", docSize-64)
	var stream bytes.Buffer
	for i := range int64(numDocs) {
		raw, err := bson.Marshal(bson.D{{"_id", i}, {"p", payload}})
		require.NoError(t, err)
		stream.Write(raw)
	}

	restore := newTestMongoRestore(1, 1000)
	reader := newBytesPosReader(stream.Bytes())
	bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

	var flushSizes []int
	var flushBytes []int
	res := restore.restoreCollection(
		"testdb",
		"large",
		bsonSource,
		reader,
		int64(stream.Len()),
		func(docLimit int) bulkInserter {
			return newFakeBulkInserter(
				docLimit,
				true,
				func(docs [][]byte) (*mongo.BulkWriteResult, error) {
					total := 0
					for _, d := range docs {
						total += len(d)
					}
					flushSizes = append(flushSizes, len(docs))
					flushBytes = append(flushBytes, total)
					return &mongo.BulkWriteResult{InsertedCount: int64(len(docs))}, nil
				},
			)
		},
		nil,
		nil,
	)

	require.NoError(t, res.Err)
	assert.EqualValues(t, numDocs, res.Successes)
	assert.GreaterOrEqual(t, len(flushSizes), 2, "large docs must split across multiple flushes")
	for _, b := range flushBytes {
		assert.Less(t, b, db.MAX_MESSAGE_SIZE_BYTES-1024*1024)
	}
}

func TestRestoreCollectionObjCheck(t *testing.T) {
	t.Run("valid docs pass objCheck", func(t *testing.T) {
		var stream bytes.Buffer
		for i := range int64(10) {
			stream.Write(buildSizedBSONDoc(t, i, 125))
		}
		restore := newTestMongoRestore(2, 5)
		restore.objCheck = true
		reader := newBytesPosReader(stream.Bytes())
		bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

		res := restore.restoreCollection(
			"testdb", "objcheck_ok", bsonSource, reader, int64(stream.Len()),
			func(docLimit int) bulkInserter {
				return newFakeBulkInserter(
					docLimit,
					true,
					func(docs [][]byte) (*mongo.BulkWriteResult, error) {
						return &mongo.BulkWriteResult{InsertedCount: int64(len(docs))}, nil
					},
				)
			},
			nil, nil,
		)
		require.NoError(t, res.Err)
		assert.EqualValues(t, 10, res.Successes)
	})

	t.Run("invalid BSON fails objCheck", func(t *testing.T) {
		// Valid 10-byte length header, but invalid BSON element type 0x77.
		badDoc := make([]byte, 10)
		binary.LittleEndian.PutUint32(badDoc[0:4], 10)
		badDoc[4] = 0x77
		badDoc[9] = 0x00

		restore := newTestMongoRestore(1, 5)
		restore.objCheck = true
		reader := newBytesPosReader(badDoc)
		bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

		res := restore.restoreCollection(
			"testdb", "objcheck_bad", bsonSource, reader, int64(len(badDoc)),
			func(docLimit int) bulkInserter {
				return newFakeBulkInserter(
					docLimit,
					true,
					func(docs [][]byte) (*mongo.BulkWriteResult, error) {
						return &mongo.BulkWriteResult{InsertedCount: int64(len(docs))}, nil
					},
				)
			},
			nil, nil,
		)
		require.Error(t, res.Err)
		assert.EqualValues(t, 0, res.Successes)
	})
}

func TestRestoreCollectionStopOnError(t *testing.T) {
	var stream bytes.Buffer
	for i := range int64(30) {
		stream.Write(buildSizedBSONDoc(t, i, 125))
	}

	makeDupErr := func(docs [][]byte) (*mongo.BulkWriteResult, error) {
		// Simulate 1 duplicate key error (code 11000) per batch, retaining Request pointer.
		return &mongo.BulkWriteResult{InsertedCount: int64(len(docs) - 1)},
			mongo.BulkWriteException{
				WriteErrors: []mongo.BulkWriteError{{
					Code: 11000, Message: "E11000 duplicate key",
					Request: mongo.NewInsertOneModel().SetDocument(docs[0]),
				}},
			}
	}

	t.Run("StopOnError false ignores duplicate keys", func(t *testing.T) {
		restore := newTestMongoRestore(2, 10)
		restore.OutputOptions.StopOnError = false
		reader := newBytesPosReader(stream.Bytes())
		bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

		res := restore.restoreCollection(
			"testdb", "dup_continue", bsonSource, reader, int64(stream.Len()),
			func(docLimit int) bulkInserter {
				return newFakeBulkInserter(docLimit, true, makeDupErr)
			},
			nil, nil,
		)
		require.NoError(t, res.Err)
		assert.EqualValues(t, 27, res.Successes)
		assert.EqualValues(t, 3, res.Failures)
	})

	t.Run("StopOnError true halts on duplicate key", func(t *testing.T) {
		restore := newTestMongoRestore(1, 10)
		restore.OutputOptions.StopOnError = true
		reader := newBytesPosReader(stream.Bytes())
		bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

		res := restore.restoreCollection(
			"testdb", "dup_stop", bsonSource, reader, int64(stream.Len()),
			func(docLimit int) bulkInserter {
				return newFakeBulkInserter(docLimit, true, makeDupErr)
			},
			nil, nil,
		)
		require.Error(t, res.Err)
		var bwe mongo.BulkWriteException
		require.ErrorAs(t, res.Err, &bwe)
		// Verify the retained Request document bytes in the returned error were NOT overwritten.
		require.Len(t, bwe.WriteErrors, 1)
		reqModel, ok := bwe.WriteErrors[0].Request.(*mongo.InsertOneModel)
		require.True(t, ok)
		docBytes, ok := reqModel.Document.([]byte)
		require.True(t, ok)
		assert.Equal(t, int64(0), bson.Raw(docBytes).Lookup("_id").Int64())
	})
}

func TestRestoreCollectionZeroTimestamp(t *testing.T) {
	var stream bytes.Buffer
	for i := range int64(20) {
		var doc bson.D
		if i%5 == 0 {
			doc = bson.D{{"_id", i}, {"ts", bson.Timestamp{T: 0, I: 0}}}
		} else {
			doc = bson.D{{"_id", i}, {"ts", bson.Timestamp{T: 1234, I: 1}}}
		}
		raw, err := bson.Marshal(doc)
		require.NoError(t, err)
		stream.Write(raw)
	}

	restore := newTestMongoRestore(2, 10)
	reader := newBytesPosReader(stream.Bytes())
	bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

	var emptyTsCount atomic.Int64
	var bulkCount atomic.Int64
	res := restore.restoreCollection(
		"testdb", "zero_ts", bsonSource, reader, int64(stream.Len()),
		func(docLimit int) bulkInserter {
			return newFakeBulkInserter(
				docLimit,
				false,
				func(docs [][]byte) (*mongo.BulkWriteResult, error) {
					bulkCount.Add(int64(len(docs)))
					return &mongo.BulkWriteResult{InsertedCount: int64(len(docs))}, nil
				},
			)
		},
		func(_ context.Context, rawDoc bson.Raw) error {
			emptyTsCount.Add(1)
			return nil
		},
		nil,
	)

	require.NoError(t, res.Err)
	assert.EqualValues(t, 4, emptyTsCount.Load())
	assert.EqualValues(t, 16, bulkCount.Load())
	assert.EqualValues(t, 20, res.Successes)
	assert.EqualValues(t, 0, res.Failures)
}

func TestRestoreCollectionTimeseriesMixedSchemaRetry(t *testing.T) {
	for _, tc := range []struct {
		name      string
		numDocs   int
		batchSize int
	}{
		{"partial_batch", 5, 10},
		{"full_batch", 10, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stream bytes.Buffer
			for i := range int64(tc.numDocs) {
				stream.Write(buildSizedBSONDoc(t, i, 125))
			}

			restore := newTestMongoRestore(1, tc.batchSize)
			reader := newBytesPosReader(stream.Bytes())
			bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

			var enabled atomic.Bool
			var enableCalls atomic.Int32
			var retriedIDs []int64

			res := restore.restoreCollection(
				"testdb", "system.buckets.ts", bsonSource, reader, int64(stream.Len()),
				func(docLimit int) bulkInserter {
					return newFakeBulkInserter(
						docLimit,
						true,
						func(docs [][]byte) (*mongo.BulkWriteResult, error) {
							if !enabled.Load() {
								return nil, mongo.CommandError{
									Code:    db.ErrCannotInsertTimeseriesBucketsWithMixedSchema,
									Message: "mixed schema",
								}
							}
							for _, d := range docs {
								retriedIDs = append(retriedIDs, bson.Raw(d).Lookup("_id").Int64())
							}
							return &mongo.BulkWriteResult{InsertedCount: int64(len(docs))}, nil
						},
					)
				},
				nil,
				func() error {
					enableCalls.Add(1)
					enabled.Store(true)
					return nil
				},
			)

			require.NoError(t, res.Err)
			assert.EqualValues(t, 1, enableCalls.Load())
			assert.EqualValues(t, tc.numDocs, res.Successes)
			require.Len(t, retriedIDs, tc.numDocs)
			for i := range int64(tc.numDocs) {
				assert.Equal(t, i, retriedIDs[i])
			}
		})
	}
}

func TestRestoreCollectionTerminate(t *testing.T) {
	chunk := buildSizedBSONDoc(t, 1, 125)
	restore := newTestMongoRestore(4, 100)
	reader := newRepeatingPosReader(chunk, 100000)
	bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

	var flushes atomic.Int32
	res := restore.restoreCollection(
		"testdb", "term", bsonSource, reader, int64(len(chunk))*100000,
		func(docLimit int) bulkInserter {
			return newFakeBulkInserter(
				docLimit,
				true,
				func(docs [][]byte) (*mongo.BulkWriteResult, error) {
					if flushes.Add(1) >= 2 {
						restore.terminate.Store(true)
					}
					return &mongo.BulkWriteResult{InsertedCount: int64(len(docs))}, nil
				},
			)
		},
		nil, nil,
	)

	require.ErrorIs(t, res.Err, util.ErrTerminated)
	assert.Less(t, res.Successes, int64(100000))
}

func TestRestoreCollectionBSONSourceError(t *testing.T) {
	validDoc := buildSizedBSONDoc(t, 1, 125)
	// Append a truncated second document (header says 125 bytes, only 10 bytes follow).
	truncated := make([]byte, 0, len(validDoc)+14)
	truncated = append(truncated, validDoc...)
	truncated = append(truncated, validDoc[:14]...)

	restore := newTestMongoRestore(1, 10)
	reader := newBytesPosReader(truncated)
	bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

	res := restore.restoreCollection(
		"testdb", "truncated", bsonSource, reader, int64(len(truncated)),
		func(docLimit int) bulkInserter {
			return newFakeBulkInserter(
				docLimit,
				true,
				func(docs [][]byte) (*mongo.BulkWriteResult, error) {
					return &mongo.BulkWriteResult{InsertedCount: int64(len(docs))}, nil
				},
			)
		},
		nil, nil,
	)

	require.Error(t, res.Err)
	assert.Contains(t, res.Err.Error(), "reading bson input")
}

// BenchmarkRestorePipeline benchmarks the full reader -> batching -> 8-worker pipeline
// at TPC-E mean document sizes (125 B market_data, 184 B holding_history, 743 B trades).
func BenchmarkRestorePipeline(b *testing.B) {
	log.SetWriter(io.Discard)
	defer log.SetWriter(os.Stderr)

	profiles := []struct {
		name    string
		docSize int
		numDocs int
	}{
		{"market_data_125B", 125, 500_000},
		{"holding_history_184B", 184, 500_000},
		{"trades_743B", 743, 500_000},
	}

	const (
		chunkDocs = 1000
		workers   = 8
		batchSize = 1000
	)

	for _, p := range profiles {
		var chunkBuf bytes.Buffer
		for i := range int64(chunkDocs) {
			chunkBuf.Write(buildSizedBSONDoc(b, i, p.docSize))
		}
		chunk := chunkBuf.Bytes()
		repeats := p.numDocs / chunkDocs
		totalBytes := int64(len(chunk)) * int64(repeats)

		b.Run(p.name, func(b *testing.B) {
			var sink atomic.Uint64
			b.SetBytes(totalBytes)
			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				restore := newTestMongoRestore(workers, batchSize)
				reader := newRepeatingPosReader(chunk, repeats)
				bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(reader))

				res := restore.restoreCollection(
					"tpce",
					p.name,
					bsonSource,
					reader,
					totalBytes,
					func(docLimit int) bulkInserter {
						return newFakeBulkInserter(
							docLimit,
							true,
							func(docs [][]byte) (*mongo.BulkWriteResult, error) {
								var acc uint64
								for _, d := range docs {
									acc += uint64(d[0]) + uint64(d[len(d)-1])
								}
								sink.Add(acc)
								return &mongo.BulkWriteResult{InsertedCount: int64(len(docs))}, nil
							},
						)
					},
					nil,
					nil,
				)
				if res.Err != nil || res.Successes != int64(p.numDocs) {
					b.Fatalf("unexpected result: %+v", res)
				}
			}

			elapsed := b.Elapsed().Seconds()
			if elapsed > 0 {
				b.ReportMetric(float64(b.N*p.numDocs)/elapsed, "docs/s")
			}
		})
	}
}

// BenchmarkRestorePipelineArchive benchmarks the end-to-end archive RegularCollectionReceiver ->
// BSONSource -> worker pipeline (matching TOOLS-4526's 64 KiB demux batching) at TPC-E doc sizes.
func BenchmarkRestorePipelineArchive(b *testing.B) {
	log.SetWriter(io.Discard)
	defer log.SetWriter(os.Stderr)

	profiles := []struct {
		name    string
		docSize int
		numDocs int
	}{
		{"market_data_125B", 125, 200_000},
		{"holding_history_184B", 184, 200_000},
		{"trades_743B", 743, 200_000},
	}

	const (
		workers   = 8
		batchSize = 1000
	)

	for _, p := range profiles {
		rawDoc := buildSizedBSONDoc(b, 1, p.docSize)
		const demuxBatchSize = 64 * 1024
		docsPerChunk := max(demuxBatchSize/p.docSize, 1)
		chunk := bytes.Repeat(rawDoc, docsPerChunk)
		numChunks := p.numDocs / docsPerChunk
		actualDocs := numChunks * docsPerChunk
		totalBytes := int64(len(chunk)) * int64(numChunks)

		startHeader, err := bson.Marshal(archive.NamespaceHeader{
			Database:   "tpce",
			Collection: p.name,
		})
		require.NoError(b, err)

		h := crc64.New(crc64.MakeTable(crc64.ECMA))
		for range numChunks {
			_, _ = h.Write(chunk)
		}
		eofHeader, err := bson.Marshal(archive.NamespaceHeader{
			Database:   "tpce",
			Collection: p.name,
			EOF:        true,
			CRC:        h.Sum64(),
		})
		require.NoError(b, err)

		b.Run(p.name, func(b *testing.B) {
			var sink atomic.Uint64
			ioBuf := make([]byte, db.MaxBSONSize)
			b.SetBytes(totalBytes)
			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				ns := "tpce." + p.name
				demux := &archive.Demultiplexer{
					NamespaceStatus: map[string]int{ns: archive.NamespaceOpened},
				}
				rcr := &archive.RegularCollectionReceiver{
					Origin: ns,
					Demux:  demux,
					Intent: &intents.Intent{DB: "tpce", C: p.name},
				}
				if err := rcr.Open(); err != nil {
					b.Fatal(err)
				}
				rcr.TakeIOBuffer(ioBuf)

				writerDone := make(chan error, 1)
				go func() {
					if err := demux.HeaderBSON(startHeader); err != nil {
						writerDone <- err
						return
					}
					for range numChunks {
						if _, err := rcr.Write(chunk); err != nil {
							writerDone <- err
							return
						}
					}
					writerDone <- demux.HeaderBSON(eofHeader)
				}()

				restore := newTestMongoRestore(workers, batchSize)
				bsonSource := db.NewDecodedBSONSource(db.NewBSONSource(rcr))

				res := restore.restoreCollection(
					"tpce",
					p.name,
					bsonSource,
					rcr,
					totalBytes,
					func(docLimit int) bulkInserter {
						return newFakeBulkInserter(
							docLimit,
							true,
							func(docs [][]byte) (*mongo.BulkWriteResult, error) {
								var acc uint64
								for _, d := range docs {
									acc += uint64(d[0]) + uint64(d[len(d)-1])
								}
								sink.Add(acc)
								return &mongo.BulkWriteResult{InsertedCount: int64(len(docs))}, nil
							},
						)
					},
					nil,
					nil,
				)
				_ = rcr.Close()
				if err := <-writerDone; err != nil {
					b.Fatalf("demux writer error: %v", err)
				}
				rcr.ReleaseIOBuffer()
				if res.Err != nil || res.Successes != int64(actualDocs) {
					b.Fatalf("unexpected result: %+v (want %d)", res, actualDocs)
				}
			}

			elapsed := b.Elapsed().Seconds()
			if elapsed > 0 {
				b.ReportMetric(float64(b.N*actualDocs)/elapsed, "docs/s")
			}
		})
	}
}
