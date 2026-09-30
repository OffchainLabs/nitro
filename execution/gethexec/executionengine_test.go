// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/util/changefeed/changefeedtest"
)

func TestSequenceTransactionsMutexReleasedOnPanic(t *testing.T) {
	// Zero-value engine: sequenceTransactionsWithBlockMutex calls
	// getCurrentHeader -> s.bc.CurrentBlock() on a nil bc, which panics.
	engine := &ExecutionEngine{}

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("expected a panic but got none")
			}
		}()
		_, _, _ = engine.SequenceTransactions(nil, nil)
	}()

	// The mutex must be unlocked after the panic is recovered upstream.
	if !engine.createBlocksMutex.TryLock() {
		t.Fatal("createBlocksMutex is still locked after panic recovery; would deadlock on next call")
	}
	engine.createBlocksMutex.Unlock()
}

func TestEnqueueDelayedMessagesRejectsMisalignedBatches(t *testing.T) {
	// Queue seeded with idx 5 => expected next idx is 6, without needing a
	// blockchain for the empty-queue header fallback.
	tests := []struct {
		name        string
		firstMsgIdx uint64
		numMsgs     int
		wantNextIdx uint64
	}{
		{"aligned batch appended", 6, 2, 8},
		{"overlapping batch trimmed", 4, 4, 8},
		{"fully duplicate batch dropped", 3, 3, 6},
		{"gapped batch dropped", 8, 2, 6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			engine := &ExecutionEngine{}
			engine.delayedMsgs.Push(&delayedMsg{msgIdx: 5})

			msgs := make([]*arbostypes.L1IncomingMessage, tt.numMsgs)
			engine.EnqueueDelayedMessages(msgs, tt.firstMsgIdx)

			nextIdx, err := engine.NextDelayedMessageNumber()
			if err != nil {
				t.Fatal(err)
			}
			if nextIdx != tt.wantNextIdx {
				t.Errorf("NextDelayedMessageNumber() = %d, want %d", nextIdx, tt.wantNextIdx)
			}
			// The queue must stay contiguous from idx 5.
			for wantIdx := uint64(5); engine.delayedMsgs.Len() > 0; wantIdx++ {
				if gotIdx := engine.delayedMsgs.Pop().msgIdx; gotIdx != wantIdx {
					t.Fatalf("queue entry msgIdx = %d, want %d", gotIdx, wantIdx)
				}
			}
		})
	}
}

// Uses a zero-value ExecutionEngine so createBlockFromNextMessage nil-derefs;
// the test asserts the recover swallows it and the goroutine returns.
func TestPrefetchNextBlockRecoversFromPanic(t *testing.T) {
	engine := &ExecutionEngine{}

	done := make(chan struct{})
	var recovered any
	go func() {
		defer func() {
			recovered = recover()
			close(done)
		}()
		engine.prefetchNextBlock(nil)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("prefetch goroutine did not complete; panic was not recovered")
	}

	if recovered != nil {
		t.Fatalf("panic sneaked out: %v", recovered)
	}
}

// haltFilteredTx holds delayedMsgsMutex because handleFilteredDelayedMessage expects it held.
func haltFilteredTx(engine *ExecutionEngine, hashes []common.Hash) {
	engine.delayedMsgsMutex.Lock()
	defer engine.delayedMsgsMutex.Unlock()
	engine.handleFilteredDelayedMessage(&ErrFilteredDelayedMessage{TxHashes: hashes, DelayedMsgIdx: 7})
}

func resumeFilteredTx(engine *ExecutionEngine) {
	engine.delayedMsgsMutex.Lock()
	defer engine.delayedMsgsMutex.Unlock()
	engine.clearFilteredTxWaitState()
}

func dropFilteredTx(engine *ExecutionEngine) {
	engine.delayedMsgsMutex.Lock()
	defer engine.delayedMsgsMutex.Unlock()
	engine.dropFilteredTxWaitState()
}

func TestFilteredTxWaitSignalsOnHaltAndResume(t *testing.T) {
	engine := &ExecutionEngine{}
	first := common.Hash{1}
	second := common.Hash{2}

	changed, unsubscribe := engine.SubscribeWaitingForFilteredTx(t)
	defer unsubscribe()

	haltFilteredTx(engine, []common.Hash{first})
	changefeedtest.RequireSignal(t, changed, "halt")
	hashes, waiting := engine.WaitingForFilteredTx(t)
	if !waiting || len(hashes) != 1 || hashes[0] != first {
		t.Fatalf("after halt: hashes=%v waiting=%v", hashes, waiting)
	}

	// A waiter matching an exact hash set needs the refresh signaled.
	haltFilteredTx(engine, []common.Hash{second})
	changefeedtest.RequireSignal(t, changed, "hash refresh")
	hashes, waiting = engine.WaitingForFilteredTx(t)
	if !waiting || len(hashes) != 1 || hashes[0] != second {
		t.Fatalf("after refresh: hashes=%v waiting=%v", hashes, waiting)
	}

	resumeFilteredTx(engine)
	changefeedtest.RequireSignal(t, changed, "resume")
	if hashes, waiting = engine.WaitingForFilteredTx(t); waiting {
		t.Fatalf("after resume: hashes=%v waiting=%v", hashes, waiting)
	}
}

func TestFilteredTxWaitDoesNotSignalWhenAlreadyClear(t *testing.T) {
	engine := &ExecutionEngine{}

	changed, unsubscribe := engine.SubscribeWaitingForFilteredTx(t)
	defer unsubscribe()

	resumeFilteredTx(engine)
	changefeedtest.RequireNoSignal(t, changed, "resume with nothing halted")
}

func TestFilteredTxWaitSignalsOnDrop(t *testing.T) {
	engine := &ExecutionEngine{}

	changed, unsubscribe := engine.SubscribeWaitingForFilteredTx(t)
	defer unsubscribe()

	dropFilteredTx(engine)
	changefeedtest.RequireNoSignal(t, changed, "drop with nothing halted")

	haltFilteredTx(engine, []common.Hash{{1}})
	changefeedtest.RequireSignal(t, changed, "halt")
	engine.delayedMsgsMutex.Lock()
	engine.waitingForFilteredTx.FirstSeen = time.Now().Add(-time.Minute)
	engine.delayedMsgsMutex.Unlock()
	engine.updateFilteredTxWaitMetric(false)
	if got := delayedSequencerFilteredTxWaitSeconds.Snapshot().Value(); got != 0 {
		t.Fatalf("while halted and not sequencing: filtered_tx_wait_seconds=%d, want 0", got)
	}
	engine.updateFilteredTxWaitMetric(true)
	if got := delayedSequencerFilteredTxWaitSeconds.Snapshot().Value(); got < 60 {
		t.Fatalf("while halted: filtered_tx_wait_seconds=%d, want at least 60", got)
	}
	dropFilteredTx(engine)
	changefeedtest.RequireSignal(t, changed, "drop")
	if hashes, waiting := engine.WaitingForFilteredTx(t); waiting {
		t.Fatalf("after drop: hashes=%v waiting=%v", hashes, waiting)
	}
	if got := delayedSequencerFilteredTxWaitSeconds.Snapshot().Value(); got != 0 {
		t.Fatalf("after drop: filtered_tx_wait_seconds=%d, want 0", got)
	}
}
