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

// latestHash must be latest.Hash() and txHash the hash of the tx passed to admitEntry with it.
// Hash may encode the whole tx, so both must be computed outside the pendingTxs mutex.
type latestHashes struct {
	latest     *types.Transaction
	latestHash common.Hash
	txHash     common.Hash
}

func newPendingTxs(priceBump uint64) *pendingTxs {
	return &pendingTxs{
		priceBump: priceBump,
		entries:   make(map[addressAndNonce]*pendingEntry),
	}
}

// The returned release func must run exactly once, when the (sender, nonce) no longer needs
// protecting.
func (f *pendingTxs) admit(sender common.Address, tx *types.Transaction, strategy orderingStrategy) (func(), error) {
	key := addressAndNonce{sender, tx.Nonce()}
	release, latest, count, countChanged, err := f.admitEntry(key, tx, latestHashes{}, strategy)
	if latest != nil {
		hashes := latestHashes{txHash: tx.Hash()}
		for latest != nil {
			hashes.latest = latest
			hashes.latestHash = latest.Hash()
			release, latest, count, countChanged, err = f.admitEntry(key, tx, hashes, strategy)
		}
	}
	if countChanged {
		// The histogram sample takes its own mutex, so it must stay outside f.mutex.
		pendingTxsCountHistogram.Update(count)
	}
	return release, err
}

// A non-nil latest means nothing was admitted. The caller must call again with hashes for that latest.
func (f *pendingTxs) admitEntry(key addressAndNonce, tx *types.Transaction, hashes latestHashes, strategy orderingStrategy) (release func(), latest *types.Transaction, count int64, countChanged bool, err error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	entry, exists := f.entries[key]
	if !exists {
		f.entries[key] = &pendingEntry{latest: tx, holders: 1}
		count = int64(len(f.entries))
		pendingTxsCountGauge.Update(count)
		return func() { f.release(key) }, nil, count, true, nil
	}
	if entry.latest != hashes.latest { // lint:allow-pointer-comparison
		return nil, entry.latest, 0, false, nil
	}
	if hashes.latestHash == hashes.txHash {
		pendingTxsAlreadyKnownCounter.Inc(1)
		return nil, nil, 0, false, txpool.ErrAlreadyKnown
	}
	if strategy != orderingStrategyPGA {
		pendingTxsNoncePendingCounter.Inc(1)
		// Outside PGA no fee bump can replace a pending tx, so the "underpriced" error text is not literal.
		return nil, nil, 0, false, txpool.ErrReplaceUnderpriced
	}
	if !isFeeBumped(entry.latest, tx, f.priceBump) {
		pendingTxsReplaceUnderpricedCounter.Inc(1)
		return nil, nil, 0, false, txpool.ErrReplaceUnderpriced
	}
	// The replaced tx stays queued, so its holder must keep the entry alive until it returns.
	pendingTxsReplacedCounter.Inc(1)
	entry.latest = tx
	entry.holders++
	return func() { f.release(key) }, nil, 0, false, nil
}

func (f *pendingTxs) release(key addressAndNonce) {
	if count, countChanged := f.releaseEntry(key); countChanged {
		pendingTxsCountHistogram.Update(count)
	}
}

func (f *pendingTxs) releaseEntry(key addressAndNonce) (count int64, countChanged bool) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	entry, exists := f.entries[key]
	if !exists {
		return 0, false
	}
	entry.holders--
	if entry.holders > 0 {
		return 0, false
	}
	delete(f.entries, key)
	count = int64(len(f.entries))
	pendingTxsCountGauge.Update(count)
	return count, true
}

func (f *pendingTxs) held(sender common.Address, nonce uint64) bool {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	_, exists := f.entries[addressAndNonce{sender, nonce}]
	return exists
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
