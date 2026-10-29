// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"math/big"
	"slices"
	"sync"
	"sync/atomic"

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

// Only the RPC path and the sweep take the mutex; the block-building thread only sets a
// hold's done flag (its queue item's returnedResult) and must never wait on it. admit reads the flags itself, so a pair is free
// the moment its last queue item returns; the sweep only bounds memory and refreshes the gauge.
type pendingTxs struct {
	priceBump uint64
	mutex     sync.Mutex
	entries   map[addressAndNonce][]*pendingHold // oldest first; the last live one is the latest tx
}

// pendingHold is one submission's claim on its (sender, nonce) pair. It ends only when its
// queue item returns: a live item may outlast any deadline taken from the current config.
type pendingHold struct {
	key addressAndNonce
	tx  *types.Transaction
	// Shared with the queue item as its returnedResult, so returning the result ends the hold.
	// The hold owns it because it exists before the item does.
	done *atomic.Bool
}

func newPendingTxs(priceBump uint64) *pendingTxs {
	return &pendingTxs{
		priceBump: priceBump,
		entries:   make(map[addressAndNonce][]*pendingHold),
	}
}

// admit returns the hold whose done flag the queue item must share, or forget if never queued.
func (f *pendingTxs) admit(sender common.Address, tx *types.Transaction, strategy orderingStrategy) (*pendingHold, error) {
	key := addressAndNonce{sender, tx.Nonce()}
	hold := &pendingHold{key: key, tx: tx, done: &atomic.Bool{}}
	f.mutex.Lock()
	defer f.mutex.Unlock()
	live := f.liveHolds(key)
	if len(live) == 0 {
		f.entries[key] = []*pendingHold{hold}
		f.updateCountMetrics()
		return hold, nil
	}
	latest := live[len(live)-1].tx
	if latest.Hash() == tx.Hash() {
		pendingTxsAlreadyKnownCounter.Inc(1)
		return nil, txpool.ErrAlreadyKnown
	}
	if strategy != orderingStrategyPGA {
		pendingTxsNoncePendingCounter.Inc(1)
		// Outside PGA no fee bump can replace a pending tx, so the "underpriced" error text is not literal.
		return nil, txpool.ErrReplaceUnderpriced
	}
	if !isFeeBumped(latest, tx, f.priceBump) {
		pendingTxsReplaceUnderpricedCounter.Inc(1)
		return nil, txpool.ErrReplaceUnderpriced
	}
	// The replaced tx stays queued, so its hold must keep the entry alive until it returns.
	pendingTxsReplacedCounter.Inc(1)
	f.entries[key] = append(live, hold)
	return hold, nil
}

// liveHolds drops the ended holds of key and returns the rest. Runs under the mutex.
func (f *pendingTxs) liveHolds(key addressAndNonce) []*pendingHold {
	live := slices.DeleteFunc(f.entries[key], func(h *pendingHold) bool { return h.done.Load() })
	if len(live) == 0 {
		delete(f.entries, key)
	} else {
		f.entries[key] = live
	}
	return live
}

// sweep drops the pairs nobody resubmitted since their holds ended.
func (f *pendingTxs) sweep() {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	for key := range f.entries {
		f.liveHolds(key)
	}
	f.updateCountMetrics()
}

// forget frees a hold whose tx never got queued, on the caller (the RPC path).
func (f *pendingTxs) forget(hold *pendingHold) {
	hold.done.Store(true)
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.liveHolds(hold.key)
	f.updateCountMetrics()
}

func (f *pendingTxs) updateCountMetrics() {
	count := int64(len(f.entries))
	pendingTxsCountGauge.Update(count)
	pendingTxsCountHistogram.Update(count)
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
