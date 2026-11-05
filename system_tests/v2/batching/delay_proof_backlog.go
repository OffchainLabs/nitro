// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package batching

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

const delayProofBacklogBatches = 3

func init() {
	systest.Test(testRunBatchPosterWithDelayProofsAndBacklog,
		systest.WithoutChainOwner(),
		systest.WithRollupConfigOverride(func(c *rollupgen.Config) { c.BufferConfig.Threshold = 10 }),
		systest.WithSequencer(systest.ParentChainFaults(), systest.Config(func(c *systest.NodeConfig, _ *systest.Env) {
			// The held batch transactions never confirm, so the data poster would replace them by fee: a
			// second transaction for the same nonce, and the replay below cannot mine both. The fees are always
			// sufficient here, so replacement is purely time-triggered and pushing the first one an hour out
			// disables it for the test window.
			c.Node.BatchPoster.DataPoster.ReplacementTimes = []time.Duration{time.Hour}
		})))
}

func testRunBatchPosterWithDelayProofsAndBacklog(env *systest.Env) {
	seqInbox := env.L1.SequencerInbox()
	batchCount := func() uint64 {
		count, err := seqInbox.BatchCount(env.L1.CallOpts())
		env.Require(err)
		return count.Uint64()
	}
	initialBatchCount := batchCount()

	faults := env.L2.ParentChainFaults()
	faults.HoldTransactions(env.L1.Info.GetAddress("Sequencer"))

	// The data poster still wakes on its own schedule and re-broadcasts each queued transaction
	// unchanged: mainloop.go's tick() takes the min of ReplacementTimes[0] and the un-overridden
	// BlobTxReplacementTimes[0] (1s in the test config), floored to its 10s minWait. Those duplicates
	// are held once by hash; a different transaction for a known nonce is a fee replacement.
	heldByNonce := func() map[uint64]*types.Transaction {
		byNonce := make(map[uint64]*types.Transaction)
		for _, tx := range faults.HeldTransactions() {
			if prev, seen := byNonce[tx.Nonce()]; seen {
				env.Fail("data poster replaced its transaction for nonce %d: old hash %s, fee cap %s, new hash %s, fee cap %s",
					tx.Nonce(), prev.Hash(), prev.GasFeeCap(), tx.Hash(), tx.GasFeeCap())
			}
			byNonce[tx.Nonce()] = tx
		}
		return byNonce
	}

	env.L2.Info.GenerateAccount("User2")
	delayedTx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, common.Big1, nil)
	for i := range delayProofBacklogBatches {
		// Send transactions using the bridge to generate delay proofs
		env.SendSignedTxViaL1(delayedTx)
		// The batch closing this delayed message is the first transaction with a new nonce.
		env.WaitFor(fmt.Sprintf("batch poster tx %d of %d", i+1, delayProofBacklogBatches), func() bool {
			return len(heldByNonce()) > i
		})
	}
	held := heldByNonce()
	env.Equal(delayProofBacklogBatches, len(held), "batch poster nonces held")
	env.Equal(initialBatchCount, batchCount(), "batches landed on L1 while held")

	// Once the hold is off, the data poster's own re-broadcast can reach L1 before the
	// replay, which L1 reports as already known or, once mined, nonce too low. With one
	// transaction per nonce, the wait below still covers it.
	faults.StopHolding()
	nonces := slices.Sorted(maps.Keys(held))
	for _, nonce := range nonces {
		err := env.L1.TrySend(held[nonce])
		if err != nil && !strings.Contains(err.Error(), "nonce too low") && !strings.Contains(err.Error(), "already known") {
			env.Require(err)
		}
	}
	for _, nonce := range nonces {
		env.L1.Succeeds(held[nonce], nil)
	}
	env.Equal(initialBatchCount+delayProofBacklogBatches, batchCount(), "batch count after the replay")
}
