// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"math/big"
	"slices"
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

// Only the RPC path takes the mutex, from the handler or the goroutine that waits for its queue
// item; the block-building thread must never wait on it.
type pendingTxs struct {
	priceBump uint64
	mutex     sync.Mutex
	entries   map[addressAndNonce][]*types.Transaction // one per held submission, oldest first; the last is the latest
}

func newPendingTxs(priceBump uint64) *pendingTxs {
	return &pendingTxs{
		priceBump: priceBump,
		entries:   make(map[addressAndNonce][]*types.Transaction),
	}
}

// admit returns the release func the caller must run once its queue item has returned its
// result, or at once if the tx never got queued.
func (f *pendingTxs) admit(sender common.Address, tx *types.Transaction, strategy orderingStrategy) (func(), error) {
	key := addressAndNonce{sender, tx.Nonce()}
	release := func() { f.release(key, tx) }
	f.mutex.Lock()
	defer f.mutex.Unlock()
	held := f.entries[key]
	if len(held) == 0 {
		f.entries[key] = []*types.Transaction{tx}
		f.updateCountMetrics()
		return release, nil
	}
	latest := held[len(held)-1]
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
	// The replaced tx stays queued, so its submission must keep the entry alive until it returns.
	pendingTxsReplacedCounter.Inc(1)
	f.entries[key] = append(held, tx)
	return release, nil
}

// release drops one held submission of tx; the one before it becomes the latest again.
func (f *pendingTxs) release(key addressAndNonce, tx *types.Transaction) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	held := f.entries[key]
	i := slices.Index(held, tx)
	if i < 0 {
		return
	}
	held = slices.Delete(held, i, i+1)
	if len(held) > 0 {
		f.entries[key] = held
		return
	}
	delete(f.entries, key)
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
