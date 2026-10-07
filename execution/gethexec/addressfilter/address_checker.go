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
	store       *HashStoreSet
	workChan    chan workItem
	workerCount int

	// closeMu is held for reading across every send to workChan. Closing the channel under the
	// write lock therefore can't race a send.
	closeMu sync.RWMutex
	// closed starts true so a checker that never started does its lookups inline.
	closed   bool
	stopping <-chan struct{}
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

	c := &HashedAddressChecker{
		store:       store,
		workChan:    make(chan workItem, queueSize),
		workerCount: workerCount,
		closed:      true,
	}

	return c
}

func (c *HashedAddressChecker) Start(ctx context.Context) {
	c.StopWaiter.Start(ctx, c)
	workerCtx := c.GetContext()

	c.closeMu.Lock()
	c.closed = false
	c.stopping = workerCtx.Done()
	c.closeMu.Unlock()

	for i := 0; i < c.workerCount; i++ {
		c.LaunchThread(func(context.Context) {
			for item := range c.workChan {
				c.processItem(item)
			}
		})
	}
	// AfterFunc runs even when Start follows a stop and LaunchThread starts no workers. Its drain
	// completes anything queued in that case.
	context.AfterFunc(workerCtx, func() {
		c.closeMu.Lock()
		c.closed = true
		close(c.workChan)
		c.closeMu.Unlock()
		for item := range c.workChan {
			c.processItem(item)
		}
	})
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

// TouchAddress falls back to a lookup on the caller's goroutine when the workers are stopping or
// were never started. The answer still comes from the store instead of failing closed.
func (s *HashedAddressCheckerState) TouchAddress(touched *filter.FilteredAddressWithReason) {
	s.pending.Add(1)
	item := workItem{addr: touched, state: s}
	c := s.checker
	c.closeMu.RLock()
	defer c.closeMu.RUnlock()
	if !c.closed {
		select {
		case c.workChan <- item:
			return
		case <-c.stopping:
		}
	}
	c.processItem(item)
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
