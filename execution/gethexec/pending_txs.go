// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/metrics"
)

var (
	pendingTxsCountGauge                = metrics.NewRegisteredGauge("arb/sequencer/pending/count/gauge", nil)
	pendingTxsCountHistogram            = metrics.NewRegisteredHistogram("arb/sequencer/pending/count/histogram", nil, metrics.NewBoundedHistogramSample())
	pendingTxsAlreadyKnownCounter       = metrics.NewRegisteredCounter("arb/sequencer/pending/rejected/alreadyknown/counter", nil)
	pendingTxsNoncePendingCounter       = metrics.NewRegisteredCounter("arb/sequencer/pending/rejected/noncepending/counter", nil)
	pendingTxsReplaceUnderpricedCounter = metrics.NewRegisteredCounter("arb/sequencer/pending/rejected/replaceunderpriced/counter", nil)
	pendingTxsReplacedCounter           = metrics.NewRegisteredCounter("arb/sequencer/pending/replaced/counter", nil)
)

const countUnchanged int64 = -1

// Only the RPC path takes the mutex; the block-building thread must never wait on it.
// Every RPC submission serializes on it, so the critical section must stay limited to map
// operations, fee comparisons, and atomic metric updates.
type pendingTxs struct {
	priceBump uint64
	mutex     sync.Mutex
	entries   map[addressAndNonce]*pendingEntry
}

type pendingEntry struct {
	latest  *types.Transaction
	holders int
}

func newPendingTxs(priceBump uint64) *pendingTxs {
	return &pendingTxs{
		priceBump: priceBump,
		entries:   make(map[addressAndNonce]*pendingEntry),
	}
}

// admit returns the release func the caller must run once its submission has returned.
func (f *pendingTxs) admit(sender common.Address, tx *types.Transaction, strategy orderingStrategy) (func(), error) {
	key := addressAndNonce{sender, tx.Nonce()}
	// The first Hash call encodes and hashes the whole tx, so it must run before taking the lock.
	hash := tx.Hash()
	release, count, err := f.admitEntry(key, tx, hash, strategy)
	if count != countUnchanged {
		// The histogram sample takes its own mutex, so it must stay outside f.mutex.
		pendingTxsCountHistogram.Update(count)
	}
	return release, err
}

func (f *pendingTxs) admitEntry(key addressAndNonce, tx *types.Transaction, hash common.Hash, strategy orderingStrategy) (func(), int64, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	entry, exists := f.entries[key]
	if !exists {
		f.entries[key] = &pendingEntry{latest: tx, holders: 1}
		count := int64(len(f.entries))
		pendingTxsCountGauge.Update(count)
		return func() { f.release(key) }, count, nil
	}
	if entry.latest.Hash() == hash {
		pendingTxsAlreadyKnownCounter.Inc(1)
		return nil, countUnchanged, txpool.ErrAlreadyKnown
	}
	if strategy != orderingStrategyPGA {
		pendingTxsNoncePendingCounter.Inc(1)
		// Outside PGA no fee bump can replace a pending tx, so the "underpriced" error text is not literal.
		return nil, countUnchanged, txpool.ErrReplaceUnderpriced
	}
	if !isFeeBumped(entry.latest, tx, f.priceBump) {
		pendingTxsReplaceUnderpricedCounter.Inc(1)
		return nil, countUnchanged, txpool.ErrReplaceUnderpriced
	}
	// The replaced tx stays queued, so its holder must keep the entry alive until it returns.
	pendingTxsReplacedCounter.Inc(1)
	entry.latest = tx
	entry.holders++
	return func() { f.release(key) }, countUnchanged, nil
}

func (f *pendingTxs) release(key addressAndNonce) {
	if count := f.releaseEntry(key); count != countUnchanged {
		pendingTxsCountHistogram.Update(count)
	}
}

func (f *pendingTxs) releaseEntry(key addressAndNonce) int64 {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	entry, exists := f.entries[key]
	if !exists {
		return countUnchanged
	}
	entry.holders--
	if entry.holders > 0 {
		return countUnchanged
	}
	delete(f.entries, key)
	count := int64(len(f.entries))
	pendingTxsCountGauge.Update(count)
	return count
}

func (f *pendingTxs) len() int {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return len(f.entries)
}

func isFeeBumped(old, replacement *types.Transaction, priceBump uint64) bool {
	if old.GasFeeCapCmp(replacement) >= 0 || old.GasTipCapCmp(replacement) >= 0 {
		return false
	}
	bump := big.NewInt(100 + int64(priceBump)) // #nosec G115
	hundred := big.NewInt(100)
	thresholdFeeCap := new(big.Int).Mul(bump, old.GasFeeCap())
	thresholdFeeCap.Div(thresholdFeeCap, hundred)
	thresholdTip := new(big.Int).Mul(bump, old.GasTipCap())
	thresholdTip.Div(thresholdTip, hundred)
	return replacement.GasFeeCapIntCmp(thresholdFeeCap) >= 0 && replacement.GasTipCapIntCmp(thresholdTip) >= 0
}
