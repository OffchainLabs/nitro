// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"math/big"
	"testing"
	"time"
)

// TestExternalL1DataPosterFeeEscalation holds L1 block production so the
// batch poster's transaction sits unconfirmed, waits for the dataposter's
// replace-by-fee to fire (higher fee caps, same nonce), then releases mining
// and verifies the batch lands. Fee-market parameters shift under
// Glamsterdam-era forks (EIP-7918, EIP-7892), so replacement behavior against
// the real fee logic is worth pinning.
func TestExternalL1DataPosterFeeEscalation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true)
	builder.nodeConfig.BatchPoster.MaxDelay = -1000 * time.Hour // post immediately
	cleanup := builder.Build(t)
	defer cleanup()
	mining := builder.L1.ExternalL1Mining

	// Read the batch count from the L1 sequencer inbox contract: the node's
	// InboxTracker is nil under message extraction (MEL replaces it).
	batchCountBefore := GetBatchCount(t, builder)

	// Stop sealing, then trigger a batch: the dataposter's tx stays pending
	// and its replacement schedule (1s, 2s, ... in the test config) kicks in.
	mining.HoldMining()
	builder.L2Info.GenerateAccount("EscalationUser")
	builder.L2.TransferBalance(t, "Owner", "EscalationUser", big.NewInt(1e12), builder.L2Info)

	type feeCaps struct {
		fee *big.Int
		tip *big.Int
	}
	var replaced bool
	pollUntil(t, ctx, 90*time.Second, 500*time.Millisecond, "dataposter replace-by-fee", func() bool {
		byNonce := make(map[uint64][]feeCaps)
		for _, tx := range mining.HeldTransactions() {
			byNonce[tx.Nonce()] = append(byNonce[tx.Nonce()], feeCaps{fee: tx.GasFeeCap(), tip: tx.GasTipCap()})
		}
		for nonce, caps := range byNonce {
			for i := 1; i < len(caps); i++ {
				if caps[i].fee.Cmp(caps[i-1].fee) <= 0 {
					t.Fatalf("replacement for nonce %d did not raise the fee cap: %v -> %v", nonce, caps[i-1].fee, caps[i].fee)
				}
				if caps[i].tip.Cmp(caps[i-1].tip) < 0 {
					t.Fatalf("replacement for nonce %d lowered the tip cap: %v -> %v", nonce, caps[i-1].tip, caps[i].tip)
				}
				replaced = true
			}
		}
		return replaced
	})
	t.Log("Observed dataposter replace-by-fee with raised fee caps")

	// Resume sealing: pool selection mines the latest replacement, and the
	// batch must land.
	Require(t, mining.ReleaseMining(ctx))
	pollUntil(t, ctx, 60*time.Second, 200*time.Millisecond, "batch posted after release", func() bool {
		if GetBatchCount(t, builder) > batchCountBefore {
			return true
		}
		AdvanceL1(t, ctx, builder.L1.Client, builder.L1Info, 1)
		return false
	})
}
