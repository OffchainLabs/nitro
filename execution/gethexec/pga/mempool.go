// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package pga implements the priority mempool that backs the sequencer's Priority Gas Auction.
package pga

import (
	"math/big"

	"github.com/ethereum/go-ethereum/metrics"
)

var (
	txsAddedCounter     = metrics.NewRegisteredCounter("arb/sequencer/pga/mempool/txsadded", nil)
	txsProcessedCounter = metrics.NewRegisteredCounter("arb/sequencer/pga/mempool/txsprocessed", nil)
	txsDroppedCounter   = metrics.NewRegisteredCounter("arb/sequencer/pga/mempool/txsdropped", nil)
)

// Mempool is the priority queue backing one block's PGA rounds: transactions are keyed against the basefee fixed at
// construction, so the sequencer builds a fresh mempool per block. It is not safe for concurrent use; every method
// runs on the block-production goroutine.
type Mempool[T Tx] struct {
	heap                 txHeap[T] // the priority queue
	baseFee              *big.Int  // basefee of the block under construction
	boostDivisor         uint64    // used to compute the priority boost
	lastIncludedPriority uint64    // the priority of the last transaction included in the pga round
	maxTxDataSize        int       // block data budget the size penalty is measured against
	sizePenaltyExponent  uint      // exponent of the size penalty; 0 disables it
}

func NewMempool[T Tx](roundsPerBlock uint, baseFee *big.Int, maxTxDataSize int, sizePenaltyExponent uint) *Mempool[T] {
	if roundsPerBlock == 0 {
		panic("roundsPerBlock is zero; impossible")
	}
	return &Mempool[T]{
		boostDivisor:        2 * uint64(roundsPerBlock),
		baseFee:             baseFee,
		maxTxDataSize:       maxTxDataSize,
		sizePenaltyExponent: sizePenaltyExponent,
	}
}

// PriorityQueueLen returns the number of transactions in the priority queue.
func (m *Mempool[T]) PriorityQueueLen() int {
	return m.heap.Len()
}

// ApplyRoundBoost advances the mempool to a new PGA round: it applies the anti-starvation boost, derived from the
// last included transaction, to the transactions still in the priority queue.
func (m *Mempool[T]) ApplyRoundBoost() {
	m.heap.applyRoundBoundary(m.roundBoost())
	m.lastIncludedPriority = 0
}

// ApplySizeLimitedRoundBoost advances the mempool past a round cut short by the block data limit. Each queued
// transaction receives the round boost scaled down by its size, down to zero for a transaction that fills the block.
func (m *Mempool[T]) ApplySizeLimitedRoundBoost() {
	boost := m.roundBoost()
	if m.sizePenaltyExponent == 0 || boost == 0 {
		m.heap.applyRoundBoundary(boost)
	} else {
		m.heap.applySizeScaledRoundBoundary(boost, m.maxTxDataSize, m.sizePenaltyExponent)
	}
	m.lastIncludedPriority = 0
}

func (m *Mempool[T]) roundBoost() uint64 {
	return m.lastIncludedPriority / m.boostDivisor
}

// RecordIncludedTx records the priority of a transaction just included in the block during the current round.
func (m *Mempool[T]) RecordIncludedTx(priority uint64) {
	m.lastIncludedPriority = priority
}

// ValidateAndPeek returns the highest-priority valid transaction without removing it, discarding entries
// whose submission context has expired.
func (m *Mempool[T]) ValidateAndPeek() (emptyEntry T, found bool) {
	for m.heap.Len() > 0 {
		if entry := m.heap.peekConcrete(); entry.Validate() {
			return entry, true
		}
		m.heap.popConcrete() // expired: discard
		txsDroppedCounter.Inc(1)
	}
	return emptyEntry, false
}

// Pop removes and returns the highest-priority transaction. It does not validate, it's expected that a preceding ValidateAndPeek
// already did, and re-validating here could drop the entry the caller is about to sequence.
func (m *Mempool[T]) Pop() (emptyEntry T, found bool) {
	if m.heap.Len() == 0 {
		return emptyEntry, false
	}
	entry := m.heap.popConcrete()
	txsProcessedCounter.Inc(1)
	return entry, true
}

// Push adds a transaction, keying it against the mempool's basefee with its carried boost folded in. It reports
// whether the transaction was inserted rather than dropped.
func (m *Mempool[T]) Push(item T) bool {
	if !item.ComputePgaPriority(m.baseFee) {
		txsDroppedCounter.Inc(1)
		return false
	}
	m.heap.pushConcrete(item)
	txsAddedCounter.Inc(1)
	return true
}

// PushBatch adds a batch of transactions, keying them against the mempool's basefee with their carried boosts folded
// in. More efficient than pushing one at a time, it re-heapifies the entire queue in a single O(n) pass. It returns
// the inserted transactions, excluding the ones dropped at priority computation.
func (m *Mempool[T]) PushBatch(items []T) []T {
	validated := items[:0]
	for _, item := range items {
		if item.ComputePgaPriority(m.baseFee) {
			validated = append(validated, item)
		} else {
			txsDroppedCounter.Inc(1)
		}
	}
	m.heap.pushBatch(validated)
	txsAddedCounter.Inc(int64(len(validated)))
	return validated
}

// TakeRemaining returns all remaining transactions in the mempool.
func (m *Mempool[T]) TakeRemaining() []T {
	return m.heap.takeRemaining()
}
