// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/arbutil"
)

// backoff parameterises exponential-backoff polling.
type backoff struct {
	initial time.Duration
	max     time.Duration
	factor  float64
}

var defaultBackoff = backoff{
	initial: 50 * time.Millisecond,
	max:     2 * time.Second,
	factor:  1.5,
}

// until polls fn until done=true, fn errs, or ctx cancels. fn's error is
// treated as permanent and returned immediately. done=false + err=nil means
// "not ready yet; keep polling".
func (b backoff) until(ctx context.Context, fn func() (done bool, err error)) error {
	return b.untilNotified(ctx, nil, fn)
}

// untilNotified is until, with signal as an extra wake-up that resets the backoff.
func (b backoff) untilNotified(ctx context.Context, signal <-chan struct{}, fn func() (done bool, err error)) error {
	delay := b.initial
	for {
		done, err := fn()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-signal:
			delay = b.initial
			continue
		case <-time.After(delay): //nolint:forbidigo // backoff for conditions with no signal
		}
		delay = time.Duration(float64(delay) * b.factor)
		if delay > b.max {
			delay = b.max
		}
	}
}

// waitFor polls fn until true or ctx cancels. desc names the condition for
// the failure message.
func waitFor(ctx context.Context, desc string, fn func() bool) error {
	return waitForNotified(ctx, desc, nil, fn)
}

// waitForNotified is waitFor, woken early by signal.
func waitForNotified(ctx context.Context, desc string, signal <-chan struct{}, fn func() bool) error {
	err := defaultBackoff.untilNotified(ctx, signal, func() (bool, error) {
		return fn(), nil
	})
	if err != nil {
		return fmt.Errorf("waiting for %s: %w", desc, err)
	}
	return nil
}

// WaitForBatchCount blocks until this node has read at least n sequencer batches.
func (h *L2Handle) WaitForBatchCount(n uint64) {
	h.e.t.Helper()
	h.e.requireL1()
	source := h.Consensus.GetParentChainDataSource()
	h.e.NotNil(source, "%s reads no parent chain batches", h.name)
	var signal <-chan struct{}
	// The data source wraps this tracker. With no tracker under MEL, the wait only polls.
	if tracker := h.Consensus.InboxTracker; tracker != nil {
		var unsubscribe func()
		signal, unsubscribe = tracker.SubscribeBatchCount()
		defer unsubscribe()
	}
	var last uint64
	err := defaultBackoff.untilNotified(h.e.Ctx, signal, func() (bool, error) {
		count, err := source.GetBatchCount()
		if err != nil {
			return false, err
		}
		last = count
		return count >= n, nil
	})
	h.e.Require(err, "waiting for %s batch count >= %d (last count %d)", h.name, n, last)
}

// WaitForBatchContaining blocks until this node has read the batch holding
// message msgIdx, and returns that batch's number.
func (h *L2Handle) WaitForBatchContaining(msgIdx arbutil.MessageIndex) uint64 {
	h.e.t.Helper()
	h.e.requireL1()
	source := h.Consensus.GetParentChainDataSource()
	h.e.NotNil(source, "%s reads no parent chain batches", h.name)
	var signal <-chan struct{}
	if tracker := h.Consensus.InboxTracker; tracker != nil {
		var unsubscribe func()
		signal, unsubscribe = tracker.SubscribeBatchCount()
		defer unsubscribe()
	}
	var batchNum uint64
	err := defaultBackoff.untilNotified(h.e.Ctx, signal, func() (bool, error) {
		var found bool
		var err error
		batchNum, found, err = source.FindInboxBatchContainingMessage(msgIdx)
		return found, err
	})
	h.e.Require(err, "waiting for %s to read the batch holding message %d", h.name, msgIdx)
	return batchNum
}

// WaitForDelayedSequencerHalt blocks until this node's delayed sequencer is halted
// on exactly hashes. The sequencer stays halted until each hash is in the onchain filter.
func (h *L2Handle) WaitForDelayedSequencerHalt(hashes []common.Hash) {
	h.e.t.Helper()
	expected := make(map[common.Hash]struct{}, len(hashes))
	for _, hash := range hashes {
		expected[hash] = struct{}{}
	}
	h.waitForFilteredTxState(fmt.Sprintf("halt on %v", hashes), func(halted []common.Hash, waiting bool) bool {
		if !waiting || len(halted) != len(expected) {
			return false
		}
		for _, hash := range halted {
			if _, ok := expected[hash]; !ok {
				return false
			}
		}
		return true
	})
}

// WaitForDelayedSequencerResume blocks until this node's delayed sequencer is no
// longer halted on a filtered transaction.
func (h *L2Handle) WaitForDelayedSequencerResume() {
	h.e.t.Helper()
	h.waitForFilteredTxState("resume", func(_ []common.Hash, waiting bool) bool { return !waiting })
}

func (h *L2Handle) waitForFilteredTxState(desc string, accept func(hashes []common.Hash, waiting bool) bool) {
	h.e.t.Helper()
	h.e.requireL1()
	h.e.NotNil(h.Consensus.DelayedSequencer, "%s runs no delayed sequencer", h.name)
	// Subscribe before the first read, so a change in between wakes the wait
	// rather than being missed.
	changed, unsubscribe := h.ExecNode.SubscribeWaitingForFilteredTx(nil)
	defer unsubscribe()
	var lastHashes []common.Hash
	var lastWaiting bool
	err := waitForNotified(h.e.Ctx, h.name+" delayed sequencer to "+desc, changed, func() bool {
		lastHashes, lastWaiting = h.ExecNode.WaitingForFilteredTx(nil)
		return accept(lastHashes, lastWaiting)
	})
	h.e.Require(err, "last halted %v on %v", lastWaiting, lastHashes)
}
