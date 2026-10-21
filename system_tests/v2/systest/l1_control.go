// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
)

// AdvanceTime seals one L1 block at least d past the current head's timestamp,
// rounding d down to whole seconds. Later blocks keep the offset from wall
// clock instead of returning to it.
func (h *L1Handle) AdvanceTime(d time.Duration) {
	h.e.t.Helper()
	h.e.Require(h.miner.AdvanceTime(h.e.Ctx, d), "%s AdvanceTime %v", h.name, d)
}

// MineInOneBlock seals txs into one L1 block. It fails the scenario and mines
// nothing if any tx is invalid.
func (h *L1Handle) MineInOneBlock(txs ...*types.Transaction) {
	h.e.t.Helper()
	h.e.Require(h.miner.CommitTransactions(h.e.Ctx, txs), "%s MineInOneBlock", h.name)
}

// commitEmptyBlock seals one block with no transactions. Unlike a Faucet
// transfer, it moves no account's nonce and waits on no receipt.
func (h *L1Handle) commitEmptyBlock(ctx context.Context) error {
	return h.miner.CommitTransactions(ctx, nil)
}

func (h *L1Handle) commitEmptyBlocks(ctx context.Context, n int) error {
	for range n {
		if err := h.commitEmptyBlock(ctx); err != nil {
			return err
		}
	}
	return nil
}

// AdvanceBlocks commits n empty L1 blocks. A call through the embedded
// ChainHandle still sends Faucet transfers.
func (h *L1Handle) AdvanceBlocks(n int) {
	h.e.t.Helper()
	h.e.Require(h.commitEmptyBlocks(h.e.Ctx, n), "%s AdvanceBlocks %d", h.name, n)
}

// ReorgTo rewinds the parent chain to target. For reorgs of 64 blocks or
// fewer, geth returns the abandoned blocks' transactions to its pool.
// AdvanceBlocks' empty blocks never mine them. The test info's nonce counters
// follow the pool's pending nonces. A node keeps a reorged-out batch until a new
// batch at its index arrives.
func (h *L1Handle) ReorgTo(target *types.Header) {
	h.e.t.Helper()
	h.e.Require(h.miner.ReorgTo(h.e.Ctx, target.Hash()), "%s ReorgTo block %d", h.name, target.Number)
	h.e.Require(h.recalibrateNonces(), "%s ReorgTo recalibrate nonces", h.name)
}

// recalibrateNonces resets the test info's nonce counters to the chain's. The
// counters only ever climb. After a rewind PrepareTx would hand out a nonce
// past the account's own state. That transaction would never mine.
func (h *L1Handle) recalibrateNonces() error {
	for name, account := range h.Info.CopyAccounts() {
		if account.PrivateKey == nil {
			continue
		}
		nonce, err := h.Client.PendingNonceAt(h.e.Ctx, account.Address)
		if err != nil {
			return fmt.Errorf("PendingNonceAt %s: %w", name, err)
		}
		account.Nonce.Store(nonce)
	}
	return nil
}
