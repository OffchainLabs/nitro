// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"fmt"
	"time"

	"github.com/offchainlabs/nitro/arbnode"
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
		case <-time.After(delay):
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

// waitForCount waits until read returns a count that satisfies match, woken
// early by signal. A read error ends the wait at once.
func waitForCount(ctx context.Context, desc string, read func() (uint64, error), signal <-chan struct{}, match func(uint64) bool) error {
	var last uint64
	err := defaultBackoff.untilNotified(ctx, signal, func() (bool, error) {
		count, err := read()
		if err != nil {
			return false, err
		}
		last = count
		return match(count), nil
	})
	if err != nil {
		return fmt.Errorf("waiting for %s: %w (last count %d)", desc, err, last)
	}
	return nil
}

// WaitForBatchCount blocks until this node has read at least n sequencer batches.
func (h *L2Handle) WaitForBatchCount(n uint64) {
	h.e.t.Helper()
	desc := fmt.Sprintf("%s batch count >= %d", h.name, n)
	h.e.Require(h.waitBatchCount(desc, func(got uint64) bool { return got >= n }))
}

// WaitForExactBatchCount blocks until this node's batch count is exactly n. The
// wait continues past a higher count, because a reorg can lower the count again.
func (h *L2Handle) WaitForExactBatchCount(n uint64) {
	h.e.t.Helper()
	desc := fmt.Sprintf("%s batch count == %d", h.name, n)
	h.e.Require(h.waitBatchCount(desc, func(got uint64) bool { return got == n }))
}

// waitBatchCount reads through the data source, which wraps the tracker the wait subscribes
// to. Under MEL the wait only polls, because the extractor has no batch count feed.
func (h *L2Handle) waitBatchCount(desc string, match func(uint64) bool) error {
	var source arbnode.ParentChainDataSource
	if h.Consensus != nil {
		source = h.Consensus.GetParentChainDataSource()
	}
	if source == nil {
		return fmt.Errorf("%s reads no parent chain batches; register the scenario with systest.WithL1()", h.name)
	}
	var signal <-chan struct{}
	if tracker := h.Consensus.InboxTracker; tracker != nil {
		var unsubscribe func()
		signal, unsubscribe = tracker.SubscribeBatchCount()
		defer unsubscribe()
	}
	return waitForCount(h.e.Ctx, desc, source.GetBatchCount, signal, match)
}
