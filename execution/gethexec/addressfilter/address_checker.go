// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package addressfilter

import (
	"context"
	"sync"

	"github.com/ethereum/go-ethereum/arbitrum/filter"
	"github.com/ethereum/go-ethereum/core/state"

	"github.com/offchainlabs/nitro/util/stopwaiter"
)

// HashedAddressChecker is a global, shared address checker that filters
// transactions using a HashStoreSet. Hashing and caching are delegated to
// the stores; this checker only manages async execution and per-tx
// aggregation.
type HashedAddressChecker struct {
	stopwaiter.StopWaiter
	store    *HashStoreSet
	workChan chan workItem
}

// HashedAddressCheckerState tracks address filtering for a single transaction.
// It aggregates asynchronous checks initiated by TouchAddress and blocks
// in IsFiltered until all submitted checks complete.
type HashedAddressCheckerState struct {
	checker           *HashedAddressChecker
	mu                sync.Mutex
	filteredAddresses []filter.FilteredAddressRecord
	pending           sync.WaitGroup
}

type workItem struct {
	addr  *filter.FilteredAddressWithReason
	state *HashedAddressCheckerState
}

// NewHashedAddressChecker constructs a new checker backed by a HashStoreSet.
func NewHashedAddressChecker(
	store *HashStoreSet,
	workerCount int,
	queueSize int,
) *HashedAddressChecker {
	if store == nil {
		panic("HashStoreSet cannot be nil")
	}
	if workerCount <= 0 {
		panic("workerCount must be positive")
	}

	c := &HashedAddressChecker{
		store:    store,
		workChan: make(chan workItem, queueSize),
	}
	for range workerCount {
		c.LaunchUntrackedThread(c.worker)
	}
	return c
}

func (c *HashedAddressChecker) Start(ctx context.Context) {
	c.StopWaiter.Start(ctx, c)
}

// worker never exits, because IsFiltered waits on every queued lookup and has no way to report a
// canceled one.
func (c *HashedAddressChecker) worker() {
	for item := range c.workChan {
		c.processItem(item)
	}
}

func (c *HashedAddressChecker) NewTxState() state.AddressCheckerState {
	return &HashedAddressCheckerState{
		checker: c,
	}
}

func (c *HashedAddressChecker) processItem(item workItem) {
	defer item.state.pending.Done()
	restricted, filterSetID := c.store.IsRestricted(item.addr.Address)
	if restricted {
		item.state.report(filter.FilteredAddressRecord{
			FilterSetID:               filterSetID.String(),
			FilteredAddressWithReason: *item.addr,
		})
	}
}

func (s *HashedAddressCheckerState) TouchAddress(touched *filter.FilteredAddressWithReason) {
	s.pending.Add(1)
	s.checker.workChan <- workItem{addr: touched, state: s}
}

func (s *HashedAddressCheckerState) report(record filter.FilteredAddressRecord) {
	s.mu.Lock()
	s.filteredAddresses = append(s.filteredAddresses, record)
	s.mu.Unlock()
}

func (s *HashedAddressCheckerState) IsFiltered() (bool, []filter.FilteredAddressRecord) {
	s.pending.Wait()
	return len(s.filteredAddresses) > 0, s.filteredAddresses
}
