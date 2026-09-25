// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package batching holds batch poster tests that post from the sequencer's consensus node.
package batching

import (
	"crypto/rand"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

const maxEmptyBatchDelay = time.Second

var batchPosterTests = []systest.Scenario{
	systest.Test(testRunBatchPosterL1SurplusMatchesBatchGas, systest.WithL1(),
		systest.MinArbOS(params.ArbosVersion_50),
		systest.WithNodeConfigOverride(func(c *arbnode.Config) { c.DelayedSequencer.FinalizeDistance = 1 })),
	systest.Test(testRunBatchPosterPostsReportOnlyBatchAfterMaxEmptyBatchDelay, systest.WithL1(),
		systest.WithNodeConfigOverride(func(c *arbnode.Config) {
			c.DelayedSequencer.FinalizeDistance = 1
			c.BatchPoster.MaxEmptyBatchDelay = maxEmptyBatchDelay
			// A short non-zero max delay posts the first batch at once.
			c.BatchPoster.MaxDelay = time.Millisecond
			c.BatchPoster.PollInterval = time.Hour
		})),
}

func testRunBatchPosterL1SurplusMatchesBatchGas(env *systest.Env) {
	gasFloorPerToken := params.TxCostFloorPerToken
	l1Head := env.L1.HeaderByNumber(nil)
	if env.L1.Backend.BlockChain().Config().IsAmsterdam(l1Head.Number, l1Head.Time, 0) {
		// ArbOS still counts a zero byte as one token where EIP-7976 counts four,
		// so this only matches while the batch below stays near-incompressible.
		gasFloorPerToken = params.TxCostFloorPerToken7976
	}
	// A zero L1 price leaves the batch posting report as the only change to the surplus.
	ownerAuth := env.L2.TransactOpts("Owner")
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	tx, err := arbOwner.SetParentGasFloorPerToken(&ownerAuth, gasFloorPerToken)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	tx, err = arbOwner.SetL1PricePerUnit(&ownerAuth, big.NewInt(0))
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	tx, err = arbOwner.SetL1PricingInertia(&ownerAuth, 1)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	data := make([]byte, 70000)
	_, err = rand.Read(data)
	env.Require(err)
	to := env.L2.Info.GetAddress("Faucet")
	gas := env.L2.Info.TransferGas + 20000*uint64(len(data))
	tx = env.L2.Info.PrepareTxTo("Owner", &to, gas, common.Big0, data)
	env.L2.SendTx(tx)
	l2Block := env.L2.EnsureTxSucceeded(tx).BlockNumber.Uint64()

	source := env.L2.Consensus.GetParentChainDataSource()
	var batchNum uint64
	env.WaitFor("batch containing the large tx", func() bool {
		var found bool
		var err error
		batchNum, found, err = source.FindInboxBatchContainingMessage(arbutil.MessageIndex(l2Block))
		env.Require(err)
		return found
	})

	batchBlock, err := source.GetBatchParentChainBlock(batchNum)
	env.Require(err)
	seqInbox, err := bridgegen.NewSequencerInbox(env.L1.Info.GetAddress("SequencerInbox"), env.L1.Client)
	env.Require(err)
	// One query is enough, because the node found the batch by reading this log.
	it, err := seqInbox.FilterSequencerBatchDelivered(&bind.FilterOpts{Context: env.Ctx, Start: batchBlock, End: &batchBlock}, []*big.Int{new(big.Int).SetUint64(batchNum)}, nil, nil)
	env.Require(err)
	env.True(it.Next(), "no SequencerBatchDelivered log for batch %d in L1 block %d (filter error: %v)", batchNum, batchBlock, it.Error())
	batchTxHash := it.Event.Raw.TxHash
	env.Require(it.Close())
	batchReceipt, err := env.L1.Client.TransactionReceipt(env.Ctx, batchTxHash)
	env.Require(err)
	batchL1Block, err := env.L1.Client.HeaderByHash(env.Ctx, batchReceipt.BlockHash)
	env.Require(err)
	postCost, _ := new(big.Int).Mul(batchL1Block.BaseFee, new(big.Int).SetUint64(batchReceipt.GasUsed)).Float64()

	// The delayed sequencer reads the batch posting report only once L1 finalizes it.
	env.L1.AdvanceBlocks(2)

	// A header's nonce is its delayed message count, which this batch's report brings to batchNum+1.
	var reportBlock uint64
	next := l2Block
	env.WaitFor("L2 block that reads the batch posting report", func() bool {
		latest, err := env.L2.Client.BlockNumber(env.Ctx)
		env.Require(err)
		for ; next <= latest; next++ {
			if env.L2.HeaderByNumber(new(big.Int).SetUint64(next)).Nonce.Uint64() == batchNum+1 {
				reportBlock = next
				return true
			}
		}
		return false
	})

	gasInfo, err := precompilesgen.NewArbGasInfo(types.ArbGasInfoAddress, env.L2.Client)
	env.Require(err)
	surplusBefore, err := gasInfo.GetL1PricingSurplus(&bind.CallOpts{Context: env.Ctx, BlockNumber: new(big.Int).SetUint64(reportBlock - 1)})
	env.Require(err)
	surplusAfter, err := gasInfo.GetL1PricingSurplus(&bind.CallOpts{Context: env.Ctx, BlockNumber: new(big.Int).SetUint64(reportBlock)})
	env.Require(err)
	delta, _ := new(big.Int).Sub(surplusBefore, surplusAfter).Float64()
	env.Logf("batch post cost %v, surplus delta %v", postCost, delta)
	env.True(delta > 0, "surplus did not fall at the report: delta %v", delta)
	diff := max(delta, postCost)/min(delta, postCost) - 1
	env.True(diff <= 0.1, "surplus delta %v and batch post cost %v differ by %v, want at most 0.1", delta, postCost, diff)
}

func testRunBatchPosterPostsReportOnlyBatchAfterMaxEmptyBatchDelay(env *systest.Env) {
	poster := env.L2.Consensus.BatchPoster
	// Stopping the posting loop keeps it from racing the manual posts below.
	poster.StopAndWait()

	// The node's own count can lag the contract when the scenario starts.
	seqInbox, err := bridgegen.NewSequencerInboxCaller(env.L1.Info.GetAddress("SequencerInbox"), env.L1.Client)
	env.Require(err)
	initialBatchCount, err := seqInbox.BatchCount(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)

	posted, err := poster.MaybePostSequencerBatch(env.Ctx)
	env.Require(err)
	env.True(posted, "expected first batch to post immediately")
	env.L2.WaitForExactBatchCount(initialBatchCount.Uint64() + 1)

	posted, err = poster.MaybePostSequencerBatch(env.Ctx)
	env.Require(err)
	env.True(!posted, "expected second batch not to post before MaxEmptyBatchDelay")

	// With FinalizeDistance 1, one more L1 block releases the first batch's posting report.
	env.L1.AdvanceBlocks(1)

	// The report carries its L1 block's timestamp. On-demand mining puts that timestamp ahead
	// of wall clock, because a block mined within a second of the last gets its time plus one.
	// The poster posts only once wall clock passes the timestamp plus MaxEmptyBatchDelay.
	latestHeader := env.L1.HeaderByNumber(nil)
	l1AheadBy := time.Until(time.Unix(int64(latestHeader.Time), 0)) // #nosec G115 -- block timestamps fit in int64
	time.Sleep(l1AheadBy)
	time.Sleep(maxEmptyBatchDelay)

	posted, err = poster.MaybePostSequencerBatch(env.Ctx)
	env.Require(err)
	env.True(posted, "expected MaxEmptyBatchDelay to post a report-only batch")
}
