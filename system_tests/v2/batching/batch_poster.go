// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package batching holds tests of batches the sequencer's batch poster posts, and of batches
// a scenario posts straight to the SequencerInbox.
package batching

import (
	"math/big"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

const maxEmptyBatchDelay = time.Second

func init() {
	systest.Test(testRunBatchPosterL1SurplusMatchesBatchGas, systest.WithL1(),
		systest.MinArbOS(params.ArbosVersion_50),
		systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) { c.Node.DelayedSequencer.FinalizeDistance = 1 }))
	systest.Test(testRunBatchPosterPostsReportOnlyBatchAfterMaxEmptyBatchDelay, systest.WithL1(),
		systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
			c.Node.DelayedSequencer.FinalizeDistance = 1
			c.Node.BatchPoster.MaxEmptyBatchDelay = maxEmptyBatchDelay
			// A short non-zero max delay posts the first batch at once.
			c.Node.BatchPoster.MaxDelay = time.Millisecond
			c.Node.BatchPoster.PollInterval = time.Hour
		}))
	// The scenario posts through its own poster, which the node's poster would race.
	systest.Test(testRunBatchPosterRereadsUseAccessLists, systest.WithL1(),
		systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) { c.Node.BatchPoster.Enable = false }))
}

func testRunBatchPosterRereadsUseAccessLists(env *systest.Env) {
	base := posterConfigForL1(env, arbnode.TestBatchPosterConfig)
	env.Require(base.Validate())
	var cfg atomic.Pointer[arbnode.BatchPosterConfig]
	// Like a reload, each change stores a new config. A poster that keeps an old one fails here.
	setUseAccessLists := func(useAccessLists bool) {
		c := base
		c.UseAccessLists = useAccessLists
		cfg.Store(&c)
	}
	setUseAccessLists(true)
	poster := newBatchPosterReading(env, cfg.Load)

	to := env.L2.Info.GetAddress("Faucet")
	for _, useAccessLists := range []bool{true, false} {
		setUseAccessLists(useAccessLists)
		tx := env.L2.Info.PrepareTxTo("Owner", &to, env.L2.Info.TransferGas, common.Big1, nil)
		l2Block := env.L2.Send(tx).BlockNumber.Uint64()
		posted, err := poster.MaybePostSequencerBatch(env.Ctx)
		env.Require(err)
		env.True(posted, "no batch posted with use-access-lists=%v", useAccessLists)
		batchNum := env.L2.WaitForBatchContaining(arbutil.MessageIndex(l2Block))
		batchTx, _, err := env.L1.Client.TransactionByHash(env.Ctx, findBatchTxHash(env, batchNum))
		env.Require(err)
		if useAccessLists {
			env.NotEmpty(batchTx.AccessList(), "batch tx posted with use-access-lists on has no access list")
		} else {
			env.Empty(batchTx.AccessList(), "batch tx posted with use-access-lists off has an access list")
		}
	}
}

// findBatchTxHash returns the hash of the L1 tx that posted batchNum. The node must already have read that batch.
func findBatchTxHash(env *systest.Env, batchNum uint64) common.Hash {
	batchBlock, err := env.L2.Consensus().GetParentChainDataSource().GetBatchParentChainBlock(batchNum)
	env.Require(err)
	// One query is enough, because the node found the batch by reading this log.
	it, err := env.L1.SequencerInbox().FilterSequencerBatchDelivered(&bind.FilterOpts{Context: env.Ctx, Start: batchBlock, End: &batchBlock}, []*big.Int{new(big.Int).SetUint64(batchNum)}, nil, nil)
	env.Require(err)
	env.True(it.Next(), "no SequencerBatchDelivered log for batch %d in L1 block %d (filter error: %v)", batchNum, batchBlock, it.Error())
	txHash := it.Event.Raw.TxHash
	env.Require(it.Close())
	return txHash
}

func testRunBatchPosterL1SurplusMatchesBatchGas(env *systest.Env) {
	gasFloorPerToken := params.TxCostFloorPerToken
	// Only Amsterdam headers carry a block access list hash.
	if env.L1.HeaderByNumber(nil).BlockAccessListHash != nil {
		// ArbOS still counts a zero byte as one token where EIP-7976 counts four,
		// so this only matches while the batch below stays near-incompressible.
		gasFloorPerToken = params.TxCostFloorPerToken7976
	}
	// A zero L1 price leaves the batch posting report as the only change to the surplus.
	ownerAuth := env.L2.TransactOpts("Owner")
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	env.L2.Succeeds(arbOwner.SetParentGasFloorPerToken(&ownerAuth, gasFloorPerToken))
	env.L2.Succeeds(arbOwner.SetL1PricePerUnit(&ownerAuth, big.NewInt(0)))
	env.L2.Succeeds(arbOwner.SetL1PricingInertia(&ownerAuth, 1))

	data := testhelpers.RandomSlice(70000)
	to := env.L2.Info.GetAddress("Faucet")
	gas := env.L2.Info.TransferGas + 20000*uint64(len(data))
	tx := env.L2.Info.PrepareTxTo("Owner", &to, gas, common.Big0, data)
	l2Block := env.L2.Send(tx).BlockNumber.Uint64()

	batchNum := env.L2.WaitForBatchContaining(arbutil.MessageIndex(l2Block))
	batchTxHash := findBatchTxHash(env, batchNum)
	batchReceipt, err := env.L1.Client.TransactionReceipt(env.Ctx, batchTxHash)
	env.Require(err)
	batchL1Block := env.L1.HeaderByNumber(batchReceipt.BlockNumber)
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
	poster := env.L2.Consensus().BatchPoster
	// Stopping the posting loop keeps it from racing the manual posts below.
	poster.StopAndWait()

	// The node's own count can lag the contract when the scenario starts.
	initialBatchCount, err := env.L1.SequencerInbox().BatchCount(env.L1.CallOpts())
	env.Require(err)

	posted, err := poster.MaybePostSequencerBatch(env.Ctx)
	env.Require(err)
	env.True(posted, "expected first batch to post immediately")
	env.L2.WaitForBatchCount(initialBatchCount.Uint64() + 1)

	posted, err = poster.MaybePostSequencerBatch(env.Ctx)
	env.Require(err)
	env.True(!posted, "expected second batch not to post before MaxEmptyBatchDelay")

	// With FinalizeDistance 1, one more L1 block releases the first batch's posting report.
	env.L1.AdvanceBlocks(1)

	// The report carries its L1 block's timestamp. On-demand mining puts that timestamp ahead
	// of wall clock, because a block mined within a second of the last gets its time plus one.
	// The poster posts only once its clock passes the timestamp plus MaxEmptyBatchDelay.
	l1Head := time.Unix(int64(env.L1.HeaderByNumber(nil).Time), 0) // #nosec G115 -- block timestamps fit in int64

	// A header's nonce is its delayed message count, which the first batch's report brings to
	// initialBatchCount+1. Waiting for it first leaves the post attempt below depending only on the poster's clock.
	env.WaitFor("L2 block that reads the batch posting report", func() bool {
		return env.L2.HeaderByNumber(nil).Nonce.Uint64() > initialBatchCount.Uint64()
	})

	poster.AdvanceClockForTest(nil, max(time.Until(l1Head.Add(maxEmptyBatchDelay)), 0))
	posted, err = poster.MaybePostSequencerBatch(env.Ctx)
	env.Require(err)
	env.True(posted, "expected a report-only batch to post once the poster's clock passes MaxEmptyBatchDelay")
}
