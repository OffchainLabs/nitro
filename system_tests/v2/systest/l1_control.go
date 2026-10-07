// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
)

// AdvanceTime seals one L1 block at least d past the current head's timestamp,
// rounding d down to whole seconds. Later blocks keep the offset from wall
// clock instead of returning to it.
func (h *L1Handle) AdvanceTime(d time.Duration) {
	h.e.t.Helper()
	h.e.Require(h.external.AdvanceTime(h.e.Ctx, d), "%s AdvanceTime %v", h.name, d)
}

// ReorgTo rewinds the parent chain to target with a forkchoice update. On
// return target is the head and the test info's nonce counters match the chain.
//
// Geth returns the abandoned blocks' transactions to its pool for reorgs of 64
// blocks or fewer. To keep such a transaction unmined, a scenario spends its
// nonce.
func (h *L1Handle) ReorgTo(target *types.Header) {
	h.e.t.Helper()
	h.e.Require(externall1.ReorgTo(h.e.Ctx, h.Client.Client(), target.Hash()), "%s ReorgTo block %d", h.name, target.Number)
	h.e.Require(h.recalibrateNonces(), "%s ReorgTo recalibrate nonces", h.name)
}

// recalibrateNonces resets the test info's nonce counters to the chain's. The
// counters only ever climb. After a rewind PrepareTx would hand out a nonce
// past the account's own state. That transaction would never mine.
func (h *L1Handle) recalibrateNonces() error {
	for name, account := range h.Info.Accounts {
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
