// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// l1ControlTestTimeout is a hang backstop, not a budget: a devnet boot here
// takes well under a second.
const l1ControlTestTimeout = 2 * time.Minute

const localTxRecheckWait = 15 * time.Second

// newTestL1 returns a handle over a parent chain with no rollup and no L2 on
// it, which is all the L1 control helpers touch.
func newTestL1(t *testing.T, inProcess bool) *L1Handle {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), l1ControlTestTimeout)
	t.Cleanup(cancel)

	spec := Spec{Name: t.Name(), Topology: TopologyL1L2, InProcessL1: inProcess}
	l1 := createL1Chain(t, ctx, spec)
	t.Cleanup(l1.close)

	e := newEnv(t, ctx, spec)
	return l1.handle(e)
}

// forEachL1 runs fn once against each kind of parent chain.
func forEachL1(t *testing.T, fn func(t *testing.T, h *L1Handle)) {
	for _, inProcess := range []bool{false, true} {
		name := "external"
		if inProcess {
			name = "in-process"
		}
		t.Run(name, func(t *testing.T) { fn(t, newTestL1(t, inProcess)) })
	}
}

// mineMarkerTx returns a mined transaction with the header a reorg has to land
// on to orphan it, which is the block before the one it mined in.
func mineMarkerTx(t *testing.T, h *L1Handle) (*types.Transaction, *types.Header) {
	t.Helper()
	marker := h.Info.PrepareTx("Faucet", "Faucet", h.Info.TransferGas, common.Big1, nil)
	h.SendTx(marker)
	receipt := h.EnsureTxSucceeded(marker)
	target := h.HeaderByNumber(new(big.Int).Sub(receipt.BlockNumber, common.Big1))
	h.AdvanceBlocks(3)
	return marker, target
}

// TestL1ReorgResurrectsWithoutTheHelper asserts that a bare rewind leaves the
// orphaned transaction in the pool for the miner to seal straight back. That
// is the defect ReorgTo exists for.
func TestL1ReorgResurrectsWithoutTheHelper(t *testing.T) {
	h := newTestL1(t, true)
	marker, target := mineMarkerTx(t, h)

	block := h.Backend.BlockChain().GetBlockByHash(target.Hash())
	if block == nil {
		t.Fatalf("no block for reorg target %s", target.Hash())
	}
	// Held so the rewind cannot race a seal. Losing that race would leave the
	// marker unorphaned, and the test would then pass without showing anything.
	h.miner.mu.Lock()
	_, err := h.Backend.BlockChain().SetCanonical(block)
	h.miner.mu.Unlock()
	if err != nil {
		t.Fatalf("SetCanonical: %v", err)
	}

	h.e.WaitFor("the orphaned transaction to be mined again", func() bool {
		receipt, err := h.Client.TransactionReceipt(h.e.Ctx, marker.Hash())
		return err == nil && receipt != nil
	})
}

// TestL1ReorgToDropsAbandonedTxs asserts ReorgTo makes the target canonical,
// empties the mempool, and keeps the orphaned transaction unmined for
// localTxRecheckWait. The closing AdvanceBlocks checks nonce recalibration.
func TestL1ReorgToDropsAbandonedTxs(t *testing.T) {
	h := newTestL1(t, true)
	marker, target := mineMarkerTx(t, h)

	h.ReorgTo(target)

	// The head itself may be an empty block the miner sealed on top.
	if got := h.HeaderByNumber(target.Number).Hash(); got != target.Hash() {
		t.Fatalf("block %d is %s, want the reorg target %s", target.Number, got, target.Hash())
	}
	if pending, queued := h.Backend.TxPool().Stats(); pending+queued != 0 {
		t.Fatalf("mempool holds %d pending and %d queued, want none", pending, queued)
	}
	h.RequireNoReceipt(marker)

	// Geth's local transaction tracker, if enabled, would first resubmit 10s
	// after the node starts. The checks above finish well inside that.
	select {
	case <-time.After(localTxRecheckWait): //nolint:forbidigo // the absence must hold past the tracker's first recheck
	case <-h.e.Ctx.Done():
		t.Fatalf("context done before the tracker's first recheck: %v", h.e.Ctx.Err())
	}
	h.RequireNoReceipt(marker)

	// Last because its first transfer can be byte-identical to the marker.
	h.AdvanceBlocks(3)
}

// TestL1ReorgToUnknownBlockFailsFast asserts a target that is not on the chain
// reads as permanent. Treating it as the mempool refusal would poll until the
// scenario's context expired and then name the wrong cause.
func TestL1ReorgToUnknownBlockFailsFast(t *testing.T) {
	h := newTestL1(t, true)

	err := h.miner.reorgTo(common.Hash{0xde, 0xad})

	if err == nil {
		t.Fatal("rewinding to an unknown block returned no error")
	}
	if poolNotEmpty(err) {
		t.Fatalf("rewinding to an unknown block reads as the transient refusal: %v", err)
	}
}

// TestL1AdvanceTime asserts the head timestamp rises by at least the requested
// duration, and that exactly one block carries it.
func TestL1AdvanceTime(t *testing.T) {
	forEachL1(t, func(t *testing.T, h *L1Handle) {
		before := h.HeaderByNumber(nil)

		h.AdvanceTime(time.Hour)

		after := h.HeaderByNumber(nil)
		if got := after.Time - before.Time; got < uint64(time.Hour.Seconds()) {
			t.Fatalf("head advanced %d seconds, want at least %d", got, uint64(time.Hour.Seconds()))
		}
		if got := after.Number.Uint64() - before.Number.Uint64(); got != 1 {
			t.Fatalf("sealed %d blocks, want 1", got)
		}

		h.AdvanceTime(time.Hour)

		// A second warp must not count the first one again.
		if got := h.HeaderByNumber(nil).Time - after.Time; got >= uint64((time.Hour + time.Minute).Seconds()) {
			t.Fatalf("second warp advanced the head %d seconds, want under %d", got, uint64((time.Hour + time.Minute).Seconds()))
		}
	})
}

// TestL1AdvanceTimeHolds asserts later blocks do not undo a warp. Sealing from
// wall clock alone would undo it.
func TestL1AdvanceTimeHolds(t *testing.T) {
	forEachL1(t, func(t *testing.T, h *L1Handle) {
		h.AdvanceTime(time.Hour)
		warped := h.HeaderByNumber(nil).Time

		h.AdvanceBlocks(3)

		if got := h.HeaderByNumber(nil).Time; got <= warped {
			t.Fatalf("head time %d after three blocks, want above the warped %d", got, warped)
		}
	})
}

// TestL1AdvanceTimeWithPendingTx asserts the clock moves and the transaction
// still lands when a send races the advance. The retry path is only sometimes
// exercised because the send may mine first.
func TestL1AdvanceTimeWithPendingTx(t *testing.T) {
	forEachL1(t, func(t *testing.T, h *L1Handle) {
		before := h.HeaderByNumber(nil)

		tx := h.Info.PrepareTx("Faucet", "Faucet", h.Info.TransferGas, common.Big1, nil)
		h.SendTx(tx)
		h.AdvanceTime(time.Hour)

		h.EnsureTxSucceeded(tx)
		if got := h.HeaderByNumber(nil).Time - before.Time; got < uint64(time.Hour.Seconds()) {
			t.Fatalf("head advanced %d seconds, want at least %d", got, uint64(time.Hour.Seconds()))
		}
	})
}

// TestL1AdvanceTimeFromAheadOfWallClock asserts a warp lands d past a head
// that blocks sealed faster than one a second have pushed ahead of wall clock.
func TestL1AdvanceTimeFromAheadOfWallClock(t *testing.T) {
	forEachL1(t, func(t *testing.T, h *L1Handle) {
		h.AdvanceBlocks(20)
		before := h.HeaderByNumber(nil)

		h.AdvanceTime(time.Minute)

		if got := h.HeaderByNumber(nil).Time - before.Time; got < uint64(time.Minute.Seconds()) {
			t.Fatalf("head advanced %d seconds, want at least %d", got, uint64(time.Minute.Seconds()))
		}
	})
}
