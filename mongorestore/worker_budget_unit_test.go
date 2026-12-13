// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

//go:build unit

package mongorestore

import (
	"bytes"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mongodb/mongo-tools/common/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestNewWorkerBudgetForRestore(t *testing.T) {
	tests := []struct {
		name                   string
		numParallelCollections int
		numInsertionWorkers    int
		numDataCollections     int
		maintainInsertionOrder bool
		wantTotal              int // 0 means nil budget
	}{
		{
			name:                   "MaintainInsertionOrder disables redistribution",
			numParallelCollections: 4,
			numInsertionWorkers:    8,
			numDataCollections:     10,
			maintainInsertionOrder: true,
			wantTotal:              0,
		},
		{
			name:                   "zero data collections (users/roles-only dump) disables redistribution",
			numParallelCollections: 4,
			numInsertionWorkers:    8,
			numDataCollections:     0,
			maintainInsertionOrder: false,
			wantTotal:              0,
		},
		{
			name:                   "negative data collections disables redistribution",
			numParallelCollections: 4,
			numInsertionWorkers:    8,
			numDataCollections:     -1,
			maintainInsertionOrder: false,
			wantTotal:              0,
		},
		{
			name:                   "single collection with default -j=4 keeps explicit worker count (M30 safety)",
			numParallelCollections: 4,
			numInsertionWorkers:    2,
			numDataCollections:     1,
			maintainInsertionOrder: false,
			wantTotal:              0,
		},
		{
			name:                   "single parallel collection disables redistribution",
			numParallelCollections: 1,
			numInsertionWorkers:    8,
			numDataCollections:     10,
			maintainInsertionOrder: false,
			wantTotal:              0,
		},
		{
			name:                   "TPC-E archive 4 parallel collections x 8 workers yields budget 32",
			numParallelCollections: 4,
			numInsertionWorkers:    8,
			numDataCollections:     10,
			maintainInsertionOrder: false,
			wantTotal:              32,
		},
		{
			name:                   "fewer collections than -j caps total budget by actual collection count",
			numParallelCollections: 4,
			numInsertionWorkers:    2,
			numDataCollections:     2,
			maintainInsertionOrder: false,
			wantTotal:              4,
		},
		{
			name:                   "default -j=4 W=1 across 4 collections yields budget 4",
			numParallelCollections: 4,
			numInsertionWorkers:    1,
			numDataCollections:     4,
			maintainInsertionOrder: false,
			wantTotal:              4,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			budget := newWorkerBudgetForRestore(
				tc.numParallelCollections,
				tc.numInsertionWorkers,
				tc.numDataCollections,
				tc.maintainInsertionOrder,
			)
			if tc.wantTotal == 0 {
				require.Nil(t, budget, "expected dynamic worker budget to be disabled")
			} else {
				require.NotNil(t, budget, "expected dynamic worker budget to be enabled")
				assert.Equal(t, tc.wantTotal, budget.total, "total budget mismatch")
			}
		})
	}
}

func TestWorkerBudgetRedistributionTPCEPattern(t *testing.T) {
	budget := newWorkerBudget(32)

	// Open 4 collections concurrently (TPC-E Phase 1).
	cols := make([]*collectionBudget, 4)
	for i := range cols {
		cols[i] = budget.openCollection()
	}
	for i, c := range cols {
		got := c.acquireInitial()
		require.Equal(t, 8, got, "collection %d should start with 8 workers", i)
	}
	require.Equal(t, 32, budget.inUse)

	// Collection 3 finishes -> 3 active collections share 32 (11 + 11 + 10).
	cols[3].stopGrowing()
	for range 8 {
		cols[3].releasePermit(false)
	}
	cols[3].close()

	gained := cols[0].acquireMore() + cols[1].acquireMore() + cols[2].acquireMore()
	require.Equal(t, 8, gained, "remaining 3 collections should claim all 8 freed permits")
	require.Equal(t, 32, budget.inUse)
	assert.Equal(t, 11, cols[0].workers)
	assert.Equal(t, 11, cols[1].workers)
	assert.Equal(t, 10, cols[2].workers)

	// Collection 2 finishes -> 2 active collections share 32 (16 + 16).
	cols[2].stopGrowing()
	for range 10 {
		cols[2].releasePermit(false)
	}
	cols[2].close()

	gained = cols[0].acquireMore() + cols[1].acquireMore()
	require.Equal(t, 10, gained, "remaining 2 collections should claim all 10 freed permits")
	require.Equal(t, 32, budget.inUse)
	assert.Equal(t, 16, cols[0].workers)
	assert.Equal(t, 16, cols[1].workers)

	// Collection 1 finishes -> last collection (trades) scales up to all 32 workers.
	cols[1].stopGrowing()
	for range 16 {
		cols[1].releasePermit(false)
	}
	cols[1].close()

	gained = cols[0].acquireMore()
	require.Equal(t, 16, gained, "sole remaining collection should scale up to full budget 32")
	require.Equal(t, 32, cols[0].workers)
	require.Equal(t, 32, budget.inUse)

	// Final collection finishes cleanly.
	cols[0].stopGrowing()
	for range 32 {
		cols[0].releasePermit(false)
	}
	cols[0].close()
	require.Equal(t, 0, budget.inUse)
	require.Empty(t, budget.collections)
}

func TestWorkerBudgetPreemptionWhenStalled(t *testing.T) {
	// Simulates an archive where Collection A starts alone, scales to all 32 workers,
	// then stalls on an empty docChan while the archive switches to Collection B.
	// Collection B must wake A's idle workers via yieldCh without deadlocking.
	const totalBudget = 32
	budget := newWorkerBudget(totalBudget)

	colA := budget.openCollection()
	defer colA.close()
	initialA := colA.acquireInitial()
	require.Equal(t, totalBudget, initialA)

	docChanA := make(chan int)
	var workersA atomic.Int32
	var wgA sync.WaitGroup
	for range initialA {
		workersA.Add(1)
		wgA.Go(func() {
			var yielded bool
			defer func() {
				workersA.Add(-1)
				colA.releasePermit(yielded)
			}()
			for {
				select {
				case _, ok := <-docChanA:
					if !ok {
						return
					}
				case <-colA.yieldCh:
					if colA.tryYield() {
						yielded = true
						return
					}
				}
			}
		})
	}

	// Collection B starts while A holds all 32 permits and docChanA is stalled.
	colB := budget.openCollection()
	defer colB.close()

	gotB := colB.acquireInitial()
	require.GreaterOrEqual(t, gotB, 1, "collection B must acquire at least 1 permit promptly")

	// Wait until B scales all the way to its fair share of 16.
	deadline := time.After(2 * time.Second)
	for gotB < 16 {
		select {
		case <-colB.growCh:
			gotB += colB.acquireMore()
		case <-deadline:
			t.Fatalf("timed out waiting for collection B to reach 16 workers (got %d)", gotB)
		}
	}
	assert.Equal(t, 16, gotB, "collection B should reach fair share of 16")
	assert.Equal(t, int32(16), workersA.Load(), "collection A should yield down to 16")

	// Clean up both collections.
	colB.stopGrowing()
	for range gotB {
		colB.releasePermit(false)
	}
	colA.stopGrowing()
	close(docChanA)
	wgA.Wait()

	require.Equal(t, 0, budget.inUse)
}

func TestWorkerBudgetConcurrentStressAndCap(t *testing.T) {
	const (
		totalBudget = 16
		numColls    = 4
		docsPerColl = 400
	)
	budget := newWorkerBudget(totalBudget)

	var currentActive atomic.Int32
	var maxObserved atomic.Int32
	recordWorkerDelta := func(delta int32) {
		now := currentActive.Add(delta)
		for {
			prev := maxObserved.Load()
			if now <= prev || maxObserved.CompareAndSwap(prev, now) {
				break
			}
		}
	}

	var processed [numColls]atomic.Int32
	var wg sync.WaitGroup
	for id := range numColls {
		wg.Add(1)
		go func(collID int) {
			defer wg.Done()
			// Stagger collection start times to exercise both scale-down and scale-up.
			time.Sleep(time.Duration(collID) * 5 * time.Millisecond)

			cb := budget.openCollection()
			defer cb.close()

			docChan := make(chan int, 16)
			readerDone := make(chan struct{})
			go func() {
				defer close(readerDone)
				defer close(docChan)
				// Make earlier collections larger so later ones finish first and trigger scale-up.
				count := docsPerColl * (numColls - collID)
				for i := range count {
					docChan <- i
				}
			}()

			doneCh := make(chan struct{}, totalBudget)
			spawn := func() {
				recordWorkerDelta(1)
				go func() {
					var yielded bool
					defer func() {
						recordWorkerDelta(-1)
						cb.releasePermit(yielded)
						doneCh <- struct{}{}
					}()
					for {
						select {
						case <-cb.yieldCh:
							if cb.tryYield() {
								yielded = true
								return
							}
						default:
						}
						select {
						case _, ok := <-docChan:
							if !ok {
								return
							}
							processed[collID].Add(1)
							time.Sleep(50 * time.Microsecond)
						case <-cb.yieldCh:
							if cb.tryYield() {
								yielded = true
								return
							}
						}
					}
				}()
			}

			active := cb.acquireInitial()
			for range active {
				spawn()
			}
			growCh := cb.growCh
			rd := readerDone
			for active > 0 {
				select {
				case <-doneCh:
					active--
				case <-growCh:
					if n := cb.acquireMore(); n > 0 {
						for range n {
							spawn()
							active++
						}
					}
				case <-rd:
					rd = nil
					cb.stopGrowing()
					growCh = nil
				}
			}
		}(id)
	}

	wg.Wait()

	assert.LessOrEqual(
		t,
		int(maxObserved.Load()),
		totalBudget,
		"total concurrent insertion workers must never exceed budget",
	)
	assert.Equal(
		t,
		totalBudget,
		int(maxObserved.Load()),
		"collections should utilize the full shared budget",
	)
	for id := range numColls {
		want := int32(docsPerColl * (numColls - id))
		assert.Equal(
			t,
			want,
			processed[id].Load(),
			"collection %d must process every document without loss or duplication",
			id,
		)
	}
	assert.Equal(t, 0, budget.inUse, "all permits must be returned after completion")
	assert.Empty(t, budget.collections, "all collections must be unregistered")
}

func TestRejectNonPositiveInsertionWorkers(t *testing.T) {
	t.Run("ParseAndValidateOptions rejects zero and negative worker counts", func(t *testing.T) {
		for _, val := range []string{"0", "-1"} {
			opts, err := ParseOptions(
				[]string{NumInsertionWorkersOption, val, t.TempDir()},
				"",
				"",
			)
			require.NoError(t, err)
			restore := &MongoRestore{
				ToolOptions:   opts.ToolOptions,
				InputOptions:  opts.InputOptions,
				OutputOptions: opts.OutputOptions,
				NSOptions:     opts.NSOptions,
			}
			require.ErrorContains(
				t,
				restore.ParseAndValidateOptions(),
				"non-positive number of insertion workers",
				"expected ParseAndValidateOptions to reject %s=%s",
				NumInsertionWorkersOption,
				val,
			)
		}
	})

	t.Run(
		"RestoreCollectionToDB rejects non-positive worker count without hanging",
		func(t *testing.T) {
			// Build > insertBufferFactor (16) docs so an unguarded reader would block on docChan.
			var rawStream bytes.Buffer
			doc, err := bson.Marshal(bson.D{{"_id", 1}})
			require.NoError(t, err)
			for range insertBufferFactor + 4 {
				rawStream.Write(doc)
			}

			for _, workers := range []int{0, -1} {
				restore := &MongoRestore{
					OutputOptions: &OutputOptions{
						NumInsertionWorkers: workers,
					},
				}
				bsonSource := db.NewDecodedBSONSource(
					db.NewBSONSource(io.NopCloser(bytes.NewReader(rawStream.Bytes()))),
				)
				res := restore.RestoreCollectionToDB(
					"test",
					"coll",
					bsonSource,
					nil,
					int64(rawStream.Len()),
					"",
				)
				require.ErrorContains(
					t,
					res.Err,
					"non-positive number of insertion workers",
					"expected RestoreCollectionToDB to reject NumInsertionWorkers=%d",
					workers,
				)
			}
		})
}
