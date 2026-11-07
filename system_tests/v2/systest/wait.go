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

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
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
func (b backoff) until(ctx context.Context, fn func() (done bool, err error), wake ...<-chan struct{}) error {
	signal, stop := mergeSignals(wake...)
	defer stop()
	delay := b.initial
	timer := time.NewTimer(delay) //nolint:forbidigo // backoff for conditions with no signal
	defer timer.Stop()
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
			continue
		case <-timer.C:
		}
		delay = time.Duration(float64(delay) * b.factor)
		if delay > b.max {
			delay = b.max
		}
		timer.Reset(delay)
	}
}

// waitFor polls fn until true or ctx cancels. desc names the condition for
// the failure message.
func waitFor(ctx context.Context, desc string, fn func() bool) error {
	err := defaultBackoff.until(ctx, func() (bool, error) {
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
	// changed last counts as progress. A failed check's last is dropped, so the
	// failure reports the previous round's value.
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
	return e.awaitWith(defaultBackoff, w)
}

func (e *Env) awaitWith(b backoff, w waitSpec) error {
	start := time.Now()
	signal, stop := mergeSignals(w.signals...)
	defer stop()
	delay := b.initial
	timer := time.NewTimer(delay) //nolint:forbidigo // backoff for conditions with no signal
	defer timer.Stop()
	var last, lastAtTick string
	ticked := false
	var l1HeadAtStart uint64
	watchL1 := false
	for {
		done, current, err := w.check()
		if err != nil {
			return e.waitFailed(w, last, start, err, false)
		}
		last = current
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
			delay = b.initial
		} else {
			delay = min(time.Duration(float64(delay)*b.factor), b.max)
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
	var fatal string
	if f := e.recordedFatal(w.node); f != nil {
		fatal = fmt.Sprintf("\n%s had a fatal: %v", w.node, f)
	}
	if l1Hint {
		return fmt.Errorf("%s: %w\nno parent-chain block was mined during the wait; if this condition needs parent-chain blocks, use WaitForL1State or advance the L1%s", b.String(), err, fatal)
	}
	return fmt.Errorf("%s: %w%s", b.String(), err, fatal)
}

func (e *Env) recordedFatal(node string) error {
	for _, f := range e.L2Followers {
		if f != nil && f.name == node && f.boot != nil {
			return f.boot.fatals.get()
		}
	}
	return nil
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
	return subscribeHeads(ctx, c.Client)
}

func subscribeHeads(ctx context.Context, client *ethclient.Client) (<-chan struct{}, func()) {
	heads := make(chan *types.Header, 16)
	sub, err := client.SubscribeNewHead(ctx, heads)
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
			case <-sub.Err(): //nolint:errcheck // the wait falls back to its backoff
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
	return h.parentChainOnly || h.boot != nil && !h.boot.execCfg.Sequencer.Enable && len(h.boot.nodeCfg.Feed.Input.URL) == 0
}

func (h *L2Handle) parentDrive() func(ctx context.Context) error {
	if !h.drivesParent() {
		return nil
	}
	return h.advanceParent
}

// advanceParent mines one block on this node's parent chain. An L2 parent has
// no block builder, so it sends a transfer.
func (h *L2Handle) advanceParent(ctx context.Context) error {
	if h.onL3() {
		return h.e.L2.advanceBlock(ctx)
	}
	return h.e.L1.commitEmptyBlock(ctx)
}

// WaitForBatchCount blocks until this node has read at least n sequencer
// batches, and its batch n-1 is the one the parent chain holds. A node keeps a
// reorged-out batch until the next post replaces it, so stale batches don't count.
func (h *L2Handle) WaitForBatchCount(n uint64) {
	h.e.t.Helper()
	h.e.requireL1()
	h.e.Require(h.waitForBatchCount(n))
}

func (h *L2Handle) waitForBatchCount(n uint64) error {
	source := h.consensus.GetParentChainDataSource()
	if source == nil {
		return fmt.Errorf("%s reads no parent chain batches", h.name)
	}
	signals, unsubscribe := h.subscribeInbox((*arbnode.InboxTracker).SubscribeBatchCount)
	defer unsubscribe()
	return h.e.await(waitSpec{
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
	})
}

// WaitForBatchContaining blocks until this node has read the batch holding
// message msgIdx, as the parent chain holds it, and returns that batch's number.
func (h *L2Handle) WaitForBatchContaining(msgIdx arbutil.MessageIndex) uint64 {
	h.e.t.Helper()
	h.e.requireL1()
	source := h.consensus.GetParentChainDataSource()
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
				return false, fmt.Sprintf("batch count %d", count), errors.Join(ignoreReorgedEntry(err), countErr)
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

// WaitForParentHead blocks until this node's parent-chain reader has read block
// n or later. Node-side reads such as L1 confirmations lag the parent until then.
func (h *L2Handle) WaitForParentHead(n uint64) {
	h.e.t.Helper()
	h.e.requireL1()
	reader := h.consensus.L1Reader
	h.e.NotNil(reader, "%s reads no parent chain headers", h.name)
	h.e.Require(h.e.await(waitSpec{
		node: h.name,
		desc: fmt.Sprintf("parent-chain head at least %d", n),
		check: func() (bool, string, error) {
			header, err := reader.LastHeaderWithError()
			// A failed poll leaves no header. The reader retries it on its own.
			if header == nil {
				last := "no header yet"
				if err != nil {
					last = err.Error()
				}
				return false, last, nil
			}
			return header.Number.Uint64() >= n, header.Number.String(), nil
		},
	}))
}

func (h *L2Handle) WaitForBlock(n uint64) *types.Header {
	h.e.t.Helper()
	heads, unsubscribe := h.subscribeHeads(h.e.Ctx)
	defer unsubscribe()
	h.e.Require(h.e.await(waitSpec{
		node:    h.name,
		desc:    fmt.Sprintf("head at least block %d", n),
		signals: []<-chan struct{}{heads},
		check: func() (bool, string, error) {
			head, err := h.Client.BlockNumber(h.e.Ctx)
			return head >= n, fmt.Sprint(head), err
		},
		drive: h.parentDrive(),
	}))
	return h.HeaderByNumber(new(big.Int).SetUint64(n))
}

// WaitForDelayedMessagesRead returns the first canonical header to have read `n` delayed messages.
// It mines parent-chain blocks on any node, because the delayed sequencer waits for finality.
func (h *L2Handle) WaitForDelayedMessagesRead(n uint64) *types.Header {
	h.e.t.Helper()
	h.e.requireL1()
	heads, unsubscribe := h.subscribeHeads(h.e.Ctx)
	defer unsubscribe()
	var head *types.Header
	h.e.Require(h.e.await(waitSpec{
		node:    h.name,
		desc:    fmt.Sprintf("delayed messages read at least %d", n),
		signals: []<-chan struct{}{heads},
		check: func() (bool, string, error) {
			var err error
			head, err = h.Client.HeaderByNumber(h.e.Ctx, nil)
			if err != nil {
				return false, "", err
			}
			// A header's nonce is its count of delayed messages read.
			read := head.Nonce.Uint64()
			return read >= n, fmt.Sprint(read), nil
		},
		drive: func(ctx context.Context) error {
			for range l1BlocksPerPoll {
				if err := h.advanceParent(ctx); err != nil {
					return err
				}
			}
			return nil
		},
	}))
	// The count never falls along the canonical chain, so a binary search finds its first block.
	lo, hi := h.e.ChainConfig().ArbitrumChainParams.GenesisBlockNum, head.Number.Uint64()
	for lo < hi {
		mid := lo + (hi-lo)/2
		if h.HeaderByNumber(new(big.Int).SetUint64(mid)).Nonce.Uint64() >= n {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return h.HeaderByNumber(new(big.Int).SetUint64(lo))
}

// WaitForEvent returns the first log matching `q` on `c`'s canonical chain, from `q.FromBlock`
// or genesis, once one exists. On `env.L1` it mines blocks while nothing matches.
func (c *ChainHandle) WaitForEvent(q ethereum.FilterQuery) types.Log {
	c.e.t.Helper()
	if q.FromBlock == nil {
		q.FromBlock = common.Big0
	}
	var drive func(context.Context) error
	if c.e.L1 != nil && c == &c.e.L1.ChainHandle {
		drive = func(ctx context.Context) error { return c.e.L1.commitEmptyBlocks(ctx, l1BlocksPerPoll) }
	}
	heads, unsubscribe := c.subscribeHeads(c.e.Ctx)
	defer unsubscribe()
	var found types.Log
	var readErr error
	err := c.e.await(waitSpec{
		node:    c.name,
		desc:    fmt.Sprintf("a log from %v with topics %v", q.Addresses, q.Topics),
		signals: []<-chan struct{}{heads},
		check: func() (bool, string, error) {
			var logs []types.Log
			// `eth_getLogs` can fail while the log index trails the head, so the
			// wait retries an error and reports it at the deadline.
			logs, readErr = c.Client.FilterLogs(c.e.Ctx, q)
			if readErr != nil || len(logs) == 0 {
				return false, "no match", nil //nolint:nilerr // reported at the deadline
			}
			found = logs[0]
			return true, "", nil
		},
		drive: drive,
	})
	if err != nil && readErr != nil {
		err = fmt.Errorf("%w (last read error: %w)", err, readErr)
	}
	c.e.Require(err)
	return found
}

// batchMatchesParent reports whether this node's batch seqNum has the
// accumulator the parent chain's inbox holds at its head. A parent chain with no
// batch seqNum is a mismatch, because the inbox reverts a read past its end.
func (h *L2Handle) batchMatchesParent(source arbnode.ParentChainDataSource, seqNum uint64) (bool, error) {
	head, err := h.parentChain().Client.BlockNumber(h.e.Ctx)
	if err != nil {
		return false, err
	}
	inbox, err := bridgegen.NewSequencerInboxCaller(h.consensus.DeployInfo.SequencerInbox, h.parentChain().Client)
	if err != nil {
		return false, err
	}
	opts := &bind.CallOpts{Context: h.e.Ctx, BlockNumber: new(big.Int).SetUint64(head)}
	parentCount, err := inbox.BatchCount(opts)
	if err != nil || parentCount.Uint64() <= seqNum {
		return false, err
	}
	have, err := source.GetBatchAcc(seqNum)
	if err != nil {
		return false, ignoreReorgedEntry(err)
	}
	want, err := inbox.InboxAccs(opts, new(big.Int).SetUint64(seqNum))
	return err == nil && have == want, err
}

// WaitForMessageCount blocks until this node's consensus has stored at least n
// messages, executed or not. The count alone can't tell a reorged-out message
// from its replacement, so after a parent-chain reorg call WaitForBatchCount first.
func (h *L2Handle) WaitForMessageCount(n uint64) {
	h.e.t.Helper()
	streamer := h.consensus.TxStreamer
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
	source := h.consensus.GetParentChainDataSource()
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
	bridge, err := bridgegen.NewBridgeCaller(h.consensus.DeployInfo.Bridge, h.parentChain().Client)
	if err != nil {
		return false, err
	}
	opts := &bind.CallOpts{Context: h.e.Ctx, BlockNumber: new(big.Int).SetUint64(head)}
	parentCount, err := bridge.DelayedMessageCount(opts)
	if err != nil || parentCount.Uint64() <= seqNum {
		return false, err
	}
	have, err := source.GetDelayedAcc(seqNum)
	if err != nil {
		return false, ignoreReorgedEntry(err)
	}
	want, err := bridge.DelayedInboxAccs(opts, new(big.Int).SetUint64(seqNum))
	return err == nil && have == want, err
}

// ignoreReorgedEntry drops the error for an inbox entry that a parent-chain
// reorg deleted between a check's reads. The wait then polls again.
func ignoreReorgedEntry(err error) error {
	if errors.Is(err, arbnode.AccumulatorNotFoundErr) {
		return nil
	}
	return err
}

// subscribeInbox signals each change trackerSub reports on this node's inbox
// tracker, and each new parent-chain head, which can bring a message that
// replaces a stale one.
func (h *L2Handle) subscribeInbox(trackerSub func(*arbnode.InboxTracker) (<-chan struct{}, func())) ([]<-chan struct{}, func()) {
	heads, unsubscribeHeads := h.parentChain().subscribeHeads(h.e.Ctx)
	changes, unsubscribeChanges := trackerSub(h.consensus.InboxTracker)
	return []<-chan struct{}{heads, changes}, func() {
		unsubscribeChanges()
		unsubscribeHeads()
	}
}

// WaitForSequencerQueue blocks until at least n txs sit in this paused sequencer's incoming queue.
// It fails at once on an active sequencer, whose turns drain the queue as it fills.
func (h *L2Handle) WaitForSequencerQueue(n int) {
	h.e.t.Helper()
	seq := h.sequencer()
	h.e.Require(h.e.await(waitSpec{
		node: h.name,
		desc: fmt.Sprintf("at least %d txs in the paused sequencer's queue", n),
		check: func() (bool, string, error) {
			if seq.IsActive() {
				return false, "", errors.New("the sequencer is active")
			}
			count := seq.QueuedTxCount()
			return count >= n, fmt.Sprint(count), nil
		},
	}))
}

// WaitForSequencerQuiescent blocks until this sequencer has no regular tx queued, apart from parked
// nonce failures, and no sequencing turn running or waiting for EndSequencing. It fails at once on
// a paused sequencer that forwards, and on one that holds queued txs with no forwarder.
func (h *L2Handle) WaitForSequencerQuiescent() {
	h.e.t.Helper()
	seq := h.sequencer()
	h.e.Require(h.e.await(waitSpec{
		node: h.name,
		desc: "the sequencer to go quiescent",
		check: func() (bool, string, error) {
			// A forwarding sequencer's txs are sequenced on its forward target, which this wait doesn't watch.
			if !seq.IsActive() && seq.ForwardTarget() != "" {
				return false, "", errors.New("the sequencer is paused and forwarding")
			}
			if seq.QuiescentForTesting() {
				return true, "", nil
			}
			pending := seq.PendingRegularTxCountForTesting()
			if pending > 0 && !seq.IsActive() {
				return false, "", fmt.Errorf("%d txs are queued on a paused sequencer with no forwarder", pending)
			}
			if pending == 0 {
				return false, "a sequencing turn or forwarding pass still open", nil
			}
			return false, fmt.Sprintf("%d regular txs queued", pending), nil
		},
	}))
}

// sequencer returns this node's in-process sequencer, and fails the scenario when it has none.
func (h *L2Handle) sequencer() *gethexec.Sequencer {
	h.e.t.Helper()
	exec := h.gethExec()
	h.e.True(exec != nil && exec.Sequencer != nil, "%s doesn't sequence", h.name)
	return exec.Sequencer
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
	h.e.NotNil(h.consensus.DelayedSequencer, "%s runs no delayed sequencer", h.name)
	// Subscribe before the first read, so a change in between wakes the wait
	// rather than being missed.
	exec := h.gethExec()
	changed, unsubscribe := exec.SubscribeWaitingForFilteredTx(nil)
	defer unsubscribe()
	h.e.Require(h.e.await(waitSpec{
		node:    h.name,
		desc:    "delayed sequencer to " + desc,
		signals: []<-chan struct{}{changed},
		check: func() (bool, string, error) {
			hashes, waiting := exec.WaitingForFilteredTx(nil)
			return accept(hashes, waiting), fmt.Sprintf("halted %v on %v", waiting, hashes), nil
		},
	}))
}
