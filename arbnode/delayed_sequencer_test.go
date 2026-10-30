// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbnode

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbnode/mel"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/execution"
	"github.com/offchainlabs/nitro/util/changefeed/changefeedtest"
)

type unfinalizedDelayedFetcher struct {
	readWait func() (uint64, bool)
	count    uint64
	countErr error
	block    uint64

	midPassBlock   uint64
	midPassWaiting bool
}

func (f *unfinalizedDelayedFetcher) GetDelayedCount() (uint64, error) {
	return f.count, f.countErr
}

func (f *unfinalizedDelayedFetcher) FinalizedDelayedMessageAtPosition(
	context.Context, uint64, common.Hash, uint64,
) (*arbostypes.L1IncomingMessage, common.Hash, uint64, error) {
	f.midPassBlock, f.midPassWaiting = f.readWait()
	return nil, common.Hash{}, f.block, mel.ErrDelayedMessageNotYetFinalized
}

type noDelayedReadExec struct {
	execution.ExecutionSequencer
}

func (noDelayedReadExec) NextDelayedMessageNumber() (uint64, error) {
	return 0, nil
}

func newFinalizedBlockWaitTest(t *testing.T, fetcher *unfinalizedDelayedFetcher) (*DelayedSequencer, <-chan struct{}) {
	t.Helper()
	config := TestDelayedSequencerConfig
	seq, err := NewDelayedSequencer(nil, fetcher, nil, noDelayedReadExec{}, nil, func() *DelayedSequencerConfig { return &config })
	Require(t, err)
	fetcher.readWait = func() (uint64, bool) { return seq.WaitingForFinalizedBlock(t) }
	changed, unsubscribe := seq.SubscribeWaitingForFinalizedBlock(t)
	t.Cleanup(unsubscribe)
	return seq, changed
}

func finalizedAt(block int64) *types.Header {
	return &types.Header{Number: big.NewInt(block + TestDelayedSequencerConfig.FinalizeDistance)}
}

func requireWaitingOn(t *testing.T, seq *DelayedSequencer, want uint64) {
	t.Helper()
	if got, waiting := seq.WaitingForFinalizedBlock(t); !waiting || got != want {
		t.Fatalf("WaitingForFinalizedBlock = %d, %v, want %d, true", got, waiting, want)
	}
}

func requireNotWaiting(t *testing.T, seq *DelayedSequencer) {
	t.Helper()
	if got, waiting := seq.WaitingForFinalizedBlock(t); waiting {
		t.Fatalf("WaitingForFinalizedBlock = %d, true, want not waiting", got)
	}
}

func TestDelayedSequencerFinalizedBlockWaitNeverClearsMidPass(t *testing.T) {
	ctx := t.Context()
	fetcher := &unfinalizedDelayedFetcher{count: 1, block: 10}
	seq, changed := newFinalizedBlockWaitTest(t, fetcher)

	Require(t, seq.enqueueWithoutLockout(ctx, finalizedAt(9)))
	requireWaitingOn(t, seq, 10)
	changefeedtest.RequireSignal(t, changed, "wait on block 10")

	fetcher.block = 11
	Require(t, seq.enqueueWithoutLockout(ctx, finalizedAt(10)))
	if !fetcher.midPassWaiting || fetcher.midPassBlock != 10 {
		t.Fatalf("mid-pass WaitingForFinalizedBlock = %d, %v, want 10, true", fetcher.midPassBlock, fetcher.midPassWaiting)
	}
	requireWaitingOn(t, seq, 11)
	changefeedtest.RequireSignal(t, changed, "wait on block 11")

	fetcher.count = 0
	Require(t, seq.enqueueWithoutLockout(ctx, finalizedAt(11)))
	requireNotWaiting(t, seq)
	changefeedtest.RequireSignal(t, changed, "wait cleared")

	Require(t, seq.enqueueWithoutLockout(ctx, finalizedAt(12)))
	changefeedtest.RequireNoSignal(t, changed, "pass with no wait before or after")
}

func TestDelayedSequencerFailedPassClearsFinalizedBlockWait(t *testing.T) {
	ctx := t.Context()
	fetcher := &unfinalizedDelayedFetcher{count: 1, block: 10}
	seq, changed := newFinalizedBlockWaitTest(t, fetcher)

	Require(t, seq.enqueueWithoutLockout(ctx, finalizedAt(9)))
	requireWaitingOn(t, seq, 10)
	changefeedtest.RequireSignal(t, changed, "wait on block 10")

	fetcher.countErr = errors.New("delayed count unavailable")
	if err := seq.enqueueWithoutLockout(ctx, finalizedAt(10)); !errors.Is(err, fetcher.countErr) {
		t.Fatalf("enqueueWithoutLockout = %v, want %v", err, fetcher.countErr)
	}
	requireNotWaiting(t, seq)
	changefeedtest.RequireSignal(t, changed, "wait cleared")
}
