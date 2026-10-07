// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// l1ControlTestTimeout is a hang backstop, not a budget: a devnet boot here
// takes well under a second.
const l1ControlTestTimeout = 2 * time.Minute

// newTestL1 returns a handle over a parent chain with no rollup and no L2 on
// it, which is all the L1 control helpers touch.
func newTestL1(t *testing.T) *L1Handle {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), l1ControlTestTimeout)
	t.Cleanup(cancel)

	spec := Spec{Name: t.Name(), Topology: TopologyL1L2}
	l1 := createL1Chain(t, ctx, spec)
	t.Cleanup(l1.close)

	e := newEnv(t, ctx, spec)
	return l1.handle(e)
}

func TestL1ReorgToMakesTargetTheHead(t *testing.T) {
	h := newTestL1(t)
	target := h.HeaderByNumber(nil)
	h.AdvanceBlocks(3)

	h.ReorgTo(target)

	if got := h.HeaderByNumber(nil).Hash(); got != target.Hash() {
		t.Fatalf("head is %s after ReorgTo, want the target %s", got, target.Hash())
	}
	// User sends this transfer, not the Faucet, whose next nonce depends on when
	// its orphaned transactions return to the pool.
	tx := h.Info.PrepareTx("User", "User", h.Info.TransferGas, common.Big0, nil)
	h.SendTx(tx)
	receipt := h.EnsureTxSucceeded(tx)
	if parent := h.HeaderByNumber(receipt.BlockNumber).ParentHash; parent != target.Hash() {
		t.Fatalf("first block after ReorgTo has parent %s, want the target %s", parent, target.Hash())
	}
}

// TestL1AdvanceTime asserts the head timestamp rises by at least the requested
// duration, and that exactly one block carries it.
func TestL1AdvanceTime(t *testing.T) {
	h := newTestL1(t)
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
}

// TestL1AdvanceTimeHolds asserts later blocks do not undo a warp. Sealing from
// wall clock alone would undo it.
func TestL1AdvanceTimeHolds(t *testing.T) {
	h := newTestL1(t)
	h.AdvanceTime(time.Hour)
	warped := h.HeaderByNumber(nil).Time

	h.AdvanceBlocks(3)

	if got := h.HeaderByNumber(nil).Time; got <= warped {
		t.Fatalf("head time %d after three blocks, want above the warped %d", got, warped)
	}
}

// TestL1AdvanceTimeWithPendingTx asserts the clock moves and the transaction
// still lands when a send races the advance. The retry path is only sometimes
// exercised because the send may mine first.
func TestL1AdvanceTimeWithPendingTx(t *testing.T) {
	h := newTestL1(t)
	before := h.HeaderByNumber(nil)

	tx := h.Info.PrepareTx("Faucet", "Faucet", h.Info.TransferGas, common.Big1, nil)
	h.SendTx(tx)
	h.AdvanceTime(time.Hour)

	h.EnsureTxSucceeded(tx)
	if got := h.HeaderByNumber(nil).Time - before.Time; got < uint64(time.Hour.Seconds()) {
		t.Fatalf("head advanced %d seconds, want at least %d", got, uint64(time.Hour.Seconds()))
	}
}

// TestL1AdvanceTimeFromAheadOfWallClock asserts a warp lands d past a head
// that blocks sealed faster than one a second have pushed ahead of wall clock.
func TestL1AdvanceTimeFromAheadOfWallClock(t *testing.T) {
	h := newTestL1(t)
	h.AdvanceBlocks(20)
	before := h.HeaderByNumber(nil)

	h.AdvanceTime(time.Minute)

	if got := h.HeaderByNumber(nil).Time - before.Time; got < uint64(time.Minute.Seconds()) {
		t.Fatalf("head advanced %d seconds, want at least %d", got, uint64(time.Minute.Seconds()))
	}
}
