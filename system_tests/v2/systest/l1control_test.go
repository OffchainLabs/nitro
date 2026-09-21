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

	l1 := createL1Chain(t)
	t.Cleanup(func() {
		l1.client.Close()
		closeStack("l1", l1.stack)
	})

	e := newEnv(t, ctx, Spec{Name: t.Name()})
	return &L1Handle{
		ChainHandle: ChainHandle{Client: l1.client, Info: l1.info, e: e, name: "l1"},
		Backend:     l1.backend,
		Stack:       l1.stack,
		miner:       l1.miner,
		blobReader:  l1.blobReader,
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
