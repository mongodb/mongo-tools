// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

package mongorestore

import (
	"slices"
	"sync"
)

// workerBudget dynamically redistributes insertion worker permits across active
// collections within a fixed global cap (total). Each active collection gets a
// fair share of total, scaling up when other collections finish and yielding
// excess workers cleanly when new collections start.
type workerBudget struct {
	mu          sync.Mutex
	cond        *sync.Cond
	total       int
	inUse       int
	collections []*collectionBudget
}

type collectionBudget struct {
	budget   *workerBudget
	workers  int
	yielding int
	target   int
	draining bool
	yieldCh  chan struct{}
	growCh   chan struct{}
}

// newWorkerBudgetForRestore creates a shared workerBudget for RestoreIntents,
// or returns nil when dynamic redistribution is disabled or unnecessary (e.g.
// --maintainInsertionOrder, single collection, or NumParallelCollections <= 1).
//
// Total concurrent insertion workers across all collections never exceeds
// min(numParallelCollections, numDataCollections) * numInsertionWorkers.
func newWorkerBudgetForRestore(
	numParallelCollections int,
	numInsertionWorkers int,
	numDataCollections int,
	maintainInsertionOrder bool,
) *workerBudget {
	if maintainInsertionOrder || numInsertionWorkers <= 0 || numParallelCollections <= 1 {
		return nil
	}
	effectiveParallel := numParallelCollections
	if numDataCollections > 0 && numDataCollections < effectiveParallel {
		effectiveParallel = numDataCollections
	}
	if effectiveParallel <= 1 {
		return nil
	}
	return newWorkerBudget(effectiveParallel * numInsertionWorkers)
}

func newWorkerBudget(total int) *workerBudget {
	b := &workerBudget{total: total}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *workerBudget) openCollection() *collectionBudget {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := &collectionBudget{
		budget:  b,
		yieldCh: make(chan struct{}, b.total),
		growCh:  make(chan struct{}, 1),
	}
	b.collections = append(b.collections, c)
	b.rebalanceLocked()
	return c
}

func (b *workerBudget) rebalanceLocked() {
	active := 0
	for _, c := range b.collections {
		if !c.draining {
			active++
		}
	}
	if active == 0 {
		for _, c := range b.collections {
			c.target = 0
		}
		b.cond.Broadcast()
		return
	}

	base := b.total / active
	rem := b.total % active
	idx := 0
	for _, c := range b.collections {
		if c.draining {
			c.target = 0
			continue
		}
		target := base
		if idx < rem {
			target++
		}
		idx++
		c.target = target

		activeWorkers := c.workers - c.yielding
		if activeWorkers > c.target {
			excess := activeWorkers - c.target
			for len(c.yieldCh) < excess {
				c.yieldCh <- struct{}{}
			}
		} else if activeWorkers < c.target && b.inUse < b.total {
			select {
			case c.growCh <- struct{}{}:
			default:
			}
		}
	}
	b.cond.Broadcast()
}

// acquireInitial acquires up to this collection's fair-share target of worker
// permits, blocking until at least one permit is available if the budget is
// currently saturated by collections that are in the process of yielding.
func (c *collectionBudget) acquireInitial() int {
	b := c.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	for {
		if c.draining {
			return 0
		}
		want := c.target - c.workers
		avail := b.total - b.inUse
		if want > 0 && avail > 0 {
			take := min(want, avail)
			c.workers += take
			b.inUse += take
			return take
		}
		if c.workers > 0 {
			return 0
		}
		b.cond.Wait()
	}
}

// acquireMore non-blockingly claims any newly available permits up to this
// collection's current fair-share target.
func (c *collectionBudget) acquireMore() int {
	b := c.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if c.draining {
		return 0
	}
	for len(c.yieldCh) > 0 && c.workers-c.yielding <= c.target {
		select {
		case <-c.yieldCh:
		default:
		}
	}
	want := c.target - (c.workers - c.yielding)
	avail := b.total - b.inUse
	if want <= 0 || avail <= 0 {
		return 0
	}
	take := min(want, avail)
	c.workers += take
	b.inUse += take
	return take
}

// tryYield commits the calling worker to exit if this collection currently has
// more active workers than its fair-share target (never dropping below 1).
func (c *collectionBudget) tryYield() bool {
	b := c.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if c.draining {
		return false
	}
	activeWorkers := c.workers - c.yielding
	if activeWorkers <= 1 || activeWorkers <= c.target {
		return false
	}
	c.yielding++
	return true
}

func (c *collectionBudget) releasePermit(yielded bool) {
	b := c.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	c.workers--
	if yielded {
		c.yielding--
	}
	b.inUse--
	b.rebalanceLocked()
}

func (c *collectionBudget) stopGrowing() {
	b := c.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if c.draining {
		return
	}
	c.draining = true
	b.rebalanceLocked()
}

func (c *collectionBudget) close() {
	b := c.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	c.draining = true
	for i, col := range b.collections {
		if col == c {
			b.collections = slices.Delete(b.collections, i, i+1)
			break
		}
	}
	b.rebalanceLocked()
}
