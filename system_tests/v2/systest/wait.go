// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbnode"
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

type waitSpec struct {
	// node names the node the wait reads, and is empty for a wait on the Env.
	node    string
	desc    string
	signals []<-chan struct{}
	// check reads the condition. last describes the value it read, and a
	// changed last counts as progress.
	check func() (done bool, last string, err error)
	// drive mines parent-chain blocks after an interval with no progress. Nil
	// for a wait whose progress needs no parent-chain blocks.
	drive func(ctx context.Context) error
	// hintL1 suggests WaitForL1State on a timeout while the L1 stood still. Only
	// WaitFor sets it, because a named wait can't switch.
	hintL1 bool
}

// await runs w until its check passes, w's check errs, or Ctx ends. A signal
// triggers an immediate re-check. The backoff ticks on its own timer, so steady
// signals can't hold off a drive.
func (e *Env) await(w waitSpec) error {
	start := time.Now()
	signal, stop := mergeSignals(w.signals...)
	defer stop()
	delay := defaultBackoff.initial
	timer := time.NewTimer(delay) //nolint:forbidigo // backoff for conditions with no signal
	defer timer.Stop()
	var last, lastAtTick string
	ticked := false
	var l1HeadAtStart uint64
	watchL1 := false
	for {
		done, current, err := w.check()
		last = current
		if err != nil {
			return e.waitFailed(w, last, start, err, false)
		}
		if done {
			return nil
		}
		if w.hintL1 && !watchL1 {
			l1HeadAtStart, watchL1 = e.l1Head()
		}
		select {
		case <-e.Ctx.Done():
			hint := watchL1 && e.l1HeadUnchanged(l1HeadAtStart)
			return e.waitFailed(w, last, start, e.Ctx.Err(), hint)
		case <-signal:
			continue
		case <-timer.C:
		}
		// A drive's own blocks signal the wait, so only a changed value, never
		// a signal, resets the backoff.
		progressed := !ticked || last != lastAtTick
		lastAtTick, ticked = last, true
		if progressed {
			delay = defaultBackoff.initial
		} else {
			delay = min(time.Duration(float64(delay)*defaultBackoff.factor), defaultBackoff.max)
			if w.drive != nil {
				if err := w.drive(e.Ctx); err != nil && e.Ctx.Err() == nil {
					return e.waitFailed(w, last, start, fmt.Errorf("advance the parent chain: %w", err), false)
				}
			}
		}
		timer.Reset(delay)
	}
}

func (e *Env) waitFailed(w waitSpec, last string, start time.Time, err error, l1Hint bool) error {
	var b strings.Builder
	b.WriteString("waiting for ")
	if w.node != "" {
		b.WriteString(w.node + " ")
	}
	b.WriteString(w.desc)
	if last != "" {
		fmt.Fprintf(&b, " (last %s, after %v)", last, time.Since(start).Round(time.Second))
	} else {
		fmt.Fprintf(&b, " (after %v)", time.Since(start).Round(time.Second))
	}
	if l1Hint {
		return fmt.Errorf("%s: %w\nno parent-chain block was mined during the wait; if this condition needs parent-chain blocks, use WaitForL1State or advance the L1", b.String(), err)
	}
	return fmt.Errorf("%s: %w", b.String(), err)
}

// l1Head reads the L1 head, and reports false when the run has no L1 or the read fails.
func (e *Env) l1Head() (uint64, bool) {
	if e.L1 == nil {
		return 0, false
	}
	head, err := e.L1.Client.BlockNumber(e.Ctx)
	return head, err == nil
}

func (e *Env) l1HeadUnchanged(atStart uint64) bool {
	// Ctx has ended by now, so the read gets a short context of its own.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(e.Ctx), 5*time.Second)
	defer cancel()
	head, err := e.L1.Client.BlockNumber(ctx)
	return err == nil && head == atStart
}

// mergeSignals forwards every channel's signal to one channel, so one wait can
// watch them all. The returned function stops the forwarding.
func mergeSignals(chs ...<-chan struct{}) (<-chan struct{}, func()) {
	var live []<-chan struct{}
	for _, ch := range chs {
		if ch != nil {
			live = append(live, ch)
		}
	}
	switch len(live) {
	case 0:
		return nil, func() {}
	case 1:
		return live[0], func() {}
	}
	merged := make(chan struct{}, 1)
	done := make(chan struct{})
	var forwarders sync.WaitGroup
	for _, ch := range live {
		forwarders.Go(func() {
			for {
				select {
				case <-ch:
					select {
					case merged <- struct{}{}:
					default:
					}
				case <-done:
					return
				}
			}
		})
	}
	return merged, func() {
		close(done)
		forwarders.Wait()
	}
}

// subscribeHeads signals each new head on c. With no subscription, it returns
// a nil channel and the wait falls back to its backoff.
func (c *ChainHandle) subscribeHeads(ctx context.Context) (<-chan struct{}, func()) {
	heads := make(chan *types.Header, 16)
	sub, err := c.Client.SubscribeNewHead(ctx, heads)
	if err != nil {
		return nil, func() {}
	}
	signal := make(chan struct{}, 1)
	done := make(chan struct{})
	var forwarder sync.WaitGroup
	forwarder.Go(func() {
		for {
			select {
			case <-heads:
				select {
				case signal <- struct{}{}:
				default:
				}
			case <-sub.Err():
				return
			case <-done:
				return
			}
		}
	})
	return signal, func() {
		sub.Unsubscribe()
		close(done)
		forwarder.Wait()
	}
}

// onL3 reports whether this node runs on the L3 chain, whose parent is env.L2.
// An external follower has no boot config and only ever follows the L2.
func (h *L2Handle) onL3() bool {
	l3 := h.e.L3
	return l3 != nil && h.boot != nil && l3.boot != nil && h.boot.chainCfg.ChainID.Cmp(l3.boot.chainCfg.ChainID) == 0
}

// parentChain returns the chain this node reads its batches from.
func (h *L2Handle) parentChain() *ChainHandle {
	if h.onL3() {
		return &h.e.L2.ChainHandle
	}
	return &h.e.L1.ChainHandle
}

// drivesParent reports whether this node's waits mine parent-chain blocks,
// because a follower with no feed reads only what the on-demand parent holds.
func (h *L2Handle) drivesParent() bool {
	return h.boot != nil && !h.boot.execCfg.Sequencer.Enable && len(h.boot.nodeCfg.Feed.Input.URL) == 0
}

// parentDrive returns a drive that mines one block on this node's parent
// chain, or nil unless drivesParent. An L2 parent has no block builder, so its
// drive sends a transfer.
func (h *L2Handle) parentDrive() func(ctx context.Context) error {
	if !h.drivesParent() {
		return nil
	}
	if h.onL3() {
		return h.e.L2.advanceBlock
	}
	return h.e.L1.commitEmptyBlock
}

// WaitForBatchCount blocks until this node has read at least n sequencer
// batches, and its batch n-1 is the one the parent chain holds. A node keeps a
// reorged-out batch until the next post replaces it, so stale batches don't count.
func (h *L2Handle) WaitForBatchCount(n uint64) {
	h.e.t.Helper()
	h.e.requireL1()
	source := h.Consensus.GetParentChainDataSource()
	h.e.NotNil(source, "%s reads no parent chain batches", h.name)
	signals, unsubscribe := h.subscribeInbox((*arbnode.InboxTracker).SubscribeBatchCount)
	defer unsubscribe()
	h.e.Require(h.e.await(waitSpec{
		node:    h.name,
		desc:    fmt.Sprintf("batch count at least %d", n),
		signals: signals,
		check: func() (bool, string, error) {
			count, err := source.GetBatchCount()
			if err != nil || count < n {
				return false, fmt.Sprint(count), err
			}
			if n == 0 {
				return true, "0", nil
			}
			matches, err := h.batchMatchesParent(source, n-1)
			if !matches {
				return false, fmt.Sprintf("%d, batch %d not on the parent chain", count, n-1), err
			}
			return true, fmt.Sprint(count), nil
		},
		drive: h.parentDrive(),
	}))
}

// WaitForBatchContaining blocks until this node has read the batch holding
// message msgIdx, as the parent chain holds it, and returns that batch's number.
func (h *L2Handle) WaitForBatchContaining(msgIdx arbutil.MessageIndex) uint64 {
	h.e.t.Helper()
	h.e.requireL1()
	source := h.Consensus.GetParentChainDataSource()
	h.e.NotNil(source, "%s reads no parent chain batches", h.name)
	signals, unsubscribe := h.subscribeInbox((*arbnode.InboxTracker).SubscribeBatchCount)
	defer unsubscribe()
	var batchNum uint64
	h.e.Require(h.e.await(waitSpec{
		node:    h.name,
		desc:    fmt.Sprintf("the batch holding message %d", msgIdx),
		signals: signals,
		check: func() (bool, string, error) {
			var found bool
			var err error
			batchNum, found, err = source.FindInboxBatchContainingMessage(msgIdx)
			if err != nil || !found {
				count, countErr := source.GetBatchCount()
				return false, fmt.Sprintf("batch count %d", count), errors.Join(err, countErr)
			}
			matches, err := h.batchMatchesParent(source, batchNum)
			if !matches {
				return false, fmt.Sprintf("batch %d not on the parent chain", batchNum), err
			}
			return true, "", nil
		},
		drive: h.parentDrive(),
	}))
	return batchNum
}

// batchMatchesParent reports whether this node's batch seqNum has the
// accumulator the parent chain's inbox holds at its head. A parent chain with no
// batch seqNum is a mismatch, because the inbox reverts a read past its end.
func (h *L2Handle) batchMatchesParent(source arbnode.ParentChainDataSource, seqNum uint64) (bool, error) {
	head, err := h.parentChain().Client.BlockNumber(h.e.Ctx)
	if err != nil {
		return false, err
	}
	at := new(big.Int).SetUint64(head)
	inbox := h.Consensus.InboxReader.SequencerInbox()
	parentCount, err := inbox.GetBatchCount(h.e.Ctx, at)
	if err != nil || parentCount <= seqNum {
		return false, err
	}
	have, err := source.GetBatchAcc(seqNum)
	if err != nil {
		return false, err
	}
	want, err := inbox.GetAccumulator(h.e.Ctx, seqNum, at)
	return err == nil && have == want, err
}

// WaitForMessageCount blocks until this node's consensus has stored at least n
// messages, executed or not. The count alone can't tell a reorged-out message
// from its replacement, so after a parent-chain reorg call WaitForBatchCount first.
func (h *L2Handle) WaitForMessageCount(n uint64) {
	h.e.t.Helper()
	streamer := h.Consensus.TxStreamer
	stored, unsubscribe := streamer.SubscribeMessageCount()
	defer unsubscribe()
	h.e.Require(h.e.await(waitSpec{
		node:    h.name,
		desc:    fmt.Sprintf("message count at least %d", n),
		signals: []<-chan struct{}{stored},
		check: func() (bool, string, error) {
			count, err := streamer.GetMessageCount()
			return uint64(count) >= n, fmt.Sprint(count), err
		},
		drive: h.parentDrive(),
	}))
}

// WaitForDelayedCount blocks until this node has read at least n delayed
// messages, and its message n-1 is the one the parent chain's bridge holds. Only
// a follower with no feed mines blocks for it, so wait on the sequencer to keep
// a message unfinalized.
func (h *L2Handle) WaitForDelayedCount(n uint64) {
	h.e.t.Helper()
	h.e.requireL1()
	source := h.Consensus.GetParentChainDataSource()
	h.e.NotNil(source, "%s reads no parent chain delayed messages", h.name)
	signals, unsubscribe := h.subscribeInbox((*arbnode.InboxTracker).SubscribeDelayedCount)
	defer unsubscribe()
	h.e.Require(h.e.await(waitSpec{
		node:    h.name,
		desc:    fmt.Sprintf("delayed message count at least %d", n),
		signals: signals,
		check: func() (bool, string, error) {
			count, err := source.GetDelayedCount()
			if err != nil || count < n {
				return false, fmt.Sprint(count), err
			}
			if n == 0 {
				return true, "0", nil
			}
			matches, err := h.delayedMatchesParent(source, n-1)
			if !matches {
				return false, fmt.Sprintf("%d, delayed message %d not on the parent chain", count, n-1), err
			}
			return true, fmt.Sprint(count), nil
		},
		drive: h.parentDrive(),
	}))
}

// delayedMatchesParent reports whether this node's delayed message seqNum has
// the accumulator the parent chain's bridge holds at its head.
func (h *L2Handle) delayedMatchesParent(source arbnode.ParentChainDataSource, seqNum uint64) (bool, error) {
	head, err := h.parentChain().Client.BlockNumber(h.e.Ctx)
	if err != nil {
		return false, err
	}
	at := new(big.Int).SetUint64(head)
	bridge := h.Consensus.InboxReader.DelayedBridge()
	parentCount, err := bridge.GetMessageCount(h.e.Ctx, at)
	if err != nil || parentCount <= seqNum {
		return false, err
	}
	have, err := source.GetDelayedAcc(seqNum)
	if err != nil {
		return false, err
	}
	want, err := bridge.GetAccumulator(h.e.Ctx, seqNum, at, common.Hash{})
	return err == nil && have == want, err
}

// subscribeInbox signals each change trackerSub reports on this node's inbox
// tracker, and each new parent-chain head, which can bring a message that
// replaces a stale one. With no tracker under MEL, only the heads signal.
func (h *L2Handle) subscribeInbox(trackerSub func(*arbnode.InboxTracker) (<-chan struct{}, func())) ([]<-chan struct{}, func()) {
	heads, unsubscribeHeads := h.parentChain().subscribeHeads(h.e.Ctx)
	if tracker := h.Consensus.InboxTracker; tracker != nil {
		changes, unsubscribeChanges := trackerSub(tracker)
		return []<-chan struct{}{heads, changes}, func() {
			unsubscribeChanges()
			unsubscribeHeads()
		}
	}
	return []<-chan struct{}{heads}, unsubscribeHeads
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
