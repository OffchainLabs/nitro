// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// pgaHandlingTests cover per-transaction error paths, block limits, and the switches that
// select the PGA or FIFO orderer.
var pgaHandlingTests []systest.Scenario

func appendHandlingTest(scenario systest.Scenario, name string, opts ...systest.TestOption) {
	pgaHandlingTests = appendScenario(pgaHandlingTests, scenario, name, opts...)
}

func init() {
	// The gather-time filters (oversized tx, fee cap below basefee) run before the orderer and
	// reject with the same errors as under FIFO, while the rest of the burst is unaffected.
	name := "PGAGatherTimeFilters"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)
		pinBaseFee(env)
		baseFee := currentBaseFee(env)

		normals := []*pgaBid{
			newPGABid(env, "Bidder0", 5, 2),
			newPGABid(env, "Bidder1", 11, 1),
			newPGABid(env, "Bidder2", 23, 0),
			// The fee-cap check is a strict <, so a cap exactly at the basefee still passes.
			newPGABid(env, "Boundary", 0, 3, withLabel("fee cap at basefee"), withFeeCap(baseFee)),
		}
		oversized := newPGABid(env, "Oversized", 31, notIncluded,
			withDataLen(oversizedDataLen))
		underpriced := newPGABid(env, "Underpriced", 0, notIncluded,
			withLabel("fee cap below basefee"),
			withTipCap(common.Big1),
			withFeeCap(new(big.Int).Sub(baseFee, common.Big1)),
			withTipCheck(false))
		bids := append(append([]*pgaBid{}, normals...), oversized, underpriced)

		enqueueAndSequence(env, bids)
		env.ErrorContains(oversized.seqResult, txpool.ErrOversizedData.Error(), "oversized tx")
		env.ErrorContains(underpriced.seqResult, core.ErrFeeCapTooLow.Error(), "underpriced tx")
		env.ErrorContains(underpriced.seqResult, "maxFeePerGas:", "underpriced tx message detail")
		requireNoReceipt(env, oversized)
		requireNoReceipt(env, underpriced)
		requireIncluded(env, normals)
		block := requireSameBlock(env, normals)
		requireBlockOrder(env, normals)
		requirePaidTips(env, normals, env.L2.HeaderByNumber(block).BaseFee)
	}
	appendHandlingTest(scenario, name, withPGA, withSmallBlockDataBudget)
}

func init() {
	// A successor drained without its predecessors parks in the nonce-failure cache and is
	// revived the moment the gap closes, landing in nonce order in the same block despite its
	// higher tip.
	name := "PGANonceGapCacheRevival"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)
		sequencer := env.L2.ExecNode.Sequencer

		n0 := newPGABid(env, "Sender", 10, 0, withLabel("nonce N tip 10"))
		n1 := newPGABid(env, "Sender", 20, 1, withLabel("nonce N+1 tip 20"))
		n2 := newPGABid(env, "Sender", 90, 2, withLabel("nonce N+2 tip 90"))
		bids := []*pgaBid{n0, n1, n2}

		var wg sync.WaitGroup
		defer func() {
			sequencer.Activate()
			wg.Wait() // Workers return once env.Ctx dies, so Wait cannot hang
			env.Require(env.Ctx.Err(), "burst interrupted")
		}()

		// Submit the successor alone so it goes through a full drain and parks in the cache.
		sequencer.Pause()
		sequencer.WaitForSequencingPassForTesting()
		enqueueParked(env, []*pgaBid{n2}, &wg)
		sequencer.Activate()
		env.WaitFor("successor left the incoming queue", func() bool {
			return sequencer.QueuedTxCount() == 0
		})
		sequencer.WaitForSequencingPassForTesting()
		env.L2.RequireNoReceipt(n2.tx)

		// The predecessors release it.
		sequencer.Pause()
		sequencer.WaitForSequencingPassForTesting()
		enqueueParked(env, []*pgaBid{n0, n1}, &wg)
		sequencer.Activate()
		wg.Wait()
		env.Require(env.Ctx.Err(), "burst interrupted")

		requireIncluded(env, bids)
		block := requireSameBlock(env, bids)
		requireBlockOrder(env, bids)
		requirePaidTips(env, bids, env.L2.HeaderByNumber(block).BaseFee)
	}
	appendHandlingTest(scenario, name, withPGA)
}

const shortNonceFailureExpiry = 2 * time.Second

var withShortNonceFailureExpiry = systest.WithExecConfigOverride(func(c *gethexec.Config) {
	c.Sequencer.NonceFailureCacheExpiry = shortNonceFailureExpiry
})

func init() {
	// A parked tx whose predecessor never arrives expires with its original nonce error; the
	// queue timeout only wins if the queue context dies first.
	name := "PGANonceGapCacheExpiry"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)

		orphan := newPGABid(env, "Orphan", 10, notIncluded, withNonce(5))
		start := time.Now()
		orphan.seqResult = env.L2.Client.SendTransaction(env.Ctx, orphan.tx)
		env.ErrorContains(orphan.seqResult, core.ErrNonceTooHigh.Error(), "orphan tx")
		env.True(!strings.Contains(orphan.seqResult.Error(), context.DeadlineExceeded.Error()),
			"orphan tx returned the queue-timeout error instead of the nonce error: %v", orphan.seqResult)
		env.True(time.Since(start) >= shortNonceFailureExpiry,
			"orphan tx was rejected before the cache expiry, so it never parked")
		requireNoReceipt(env, orphan)
	}
	appendHandlingTest(scenario, name, withPGA, withShortNonceFailureExpiry)
}

func init() {
	// A tx that fails execution-time validation after being popped (it cannot pay
	// gasLimit * maxFeePerGas) is discarded with an error to the client while the bids
	// behind it still land.
	name := "PGAInvalidTxDiscarded"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)

		// Fund the account with a pittance up front so newPGABid skips its default transfer;
		// the v2 config's disabled prechecker lets the underfunded tx into the queue.
		env.L2.Info.GenerateAccount("Poor")
		env.L2.TransferBalance("Faucet", "Poor", common.Big1)
		poor := newPGABid(env, "Poor", 90, notIncluded, withLabel("poor tip 90"))
		funded := []*pgaBid{
			newPGABid(env, "Bidder0", 10, 1),
			newPGABid(env, "Bidder1", 20, 0),
		}
		bids := append([]*pgaBid{poor}, funded...)

		enqueueAndSequence(env, bids)
		env.ErrorContains(poor.seqResult, core.ErrInsufficientFunds.Error(), "poor tx")
		requireNoReceipt(env, poor)
		requireIncluded(env, funded)
		block := requireSameBlock(env, funded)
		requireBlockOrder(env, funded)
		requirePaidTips(env, funded, env.L2.HeaderByNumber(block).BaseFee)
		// The block holds the internal start-block tx and the funded bids, and nothing else.
		txCount, err := env.L2.Client.TransactionCount(env.Ctx, funded[0].receipt.BlockHash)
		env.Require(err, "TransactionCount")
		env.Equal(uint(3), txCount, "funded block tx count")
	}
	appendHandlingTest(scenario, name, withPGA)
}

func init() {
	// Each bid nearly fills the data budget, so every block takes exactly one, in descending
	// tip order. All but the last block end on the size limit in their first round, so they
	// pace at a round length rather than a full block length.
	name := "PGACalldataPushBack"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)
		sequencer := env.L2.ExecNode.Sequencer

		bids := []*pgaBid{newExactSizePGABid(env, "Exact", 1000, 0, smallBlockDataBudget)}
		for i := 1; i < 10; i++ {
			sender := fmt.Sprintf("Bidder%d", i)
			tip := uint64(1000 - 100*i) // #nosec G115 -- i < 10 keeps the tip positive
			bids = append(bids, newPGABid(env, sender, tip, i, withDataLen(fillerDataLen)))
		}
		// The budget and the per-tx limit are the same number, so an over-budget tx has no
		// block to fit in and is rejected outright.
		oversized := newPGABid(env, "Oversized", 5, notIncluded,
			withDataLen(oversizedDataLen))
		bids = append(bids, oversized)

		// Submit in ascending-tip order so FIFO inclusion, which keeps arrival order, would
		// fail the descending-tip expectation.
		submitOrder := slices.Clone(bids)
		slices.Reverse(submitOrder)
		enqueueAndSequence(env, submitOrder)
		env.ErrorContains(oversized.seqResult, txpool.ErrOversizedData.Error(), "oversized tx")
		requireNoReceipt(env, oversized)
		included := bids[:10]
		requireIncluded(env, included)
		requireBlockOrder(env, included)
		for i, bid := range included {
			receipt := bid.receipt
			if i > 0 {
				prev := included[i-1].receipt.BlockNumber
				env.EqualBig(new(big.Int).Add(prev, common.Big1), receipt.BlockNumber, "bid %s block", bid.label)
			}
			// The block holds the internal start-block tx and the bid.
			txCount, err := env.L2.Client.TransactionCount(env.Ctx, receipt.BlockHash)
			env.Require(err, "TransactionCount")
			env.Equal(uint(2), txCount, "block %v tx count", receipt.BlockNumber)
			requirePaidTip(env, receipt, env.L2.HeaderByNumber(receipt.BlockNumber).BaseFee, bid.tip)
		}
		// Round-length pacing is pinned by the deterministic BlockInterval unit tests, since
		// measuring it here would potentially flake; load can only stretch the span, so its bound is one-sided.
		first := env.L2.HeaderByNumber(included[0].receipt.BlockNumber).Time
		last := env.L2.HeaderByNumber(included[9].receipt.BlockNumber).Time
		span := time.Duration(last-first) * time.Second // #nosec G115
		// Header timestamps have second resolution, so allow one second of truncation slack.
		minSpan := time.Duration(len(included)-1)*pgaMaxBlockSpeed/pgaRoundsPerBlock - time.Second
		env.True(span >= minSpan, "%d blocks spanned only %v, less than the %v the round throttle enforces",
			len(included), span, minSpan)
		env.Zero(sequencer.QueuedTxCount(), "sequencer queue is not empty")
	}
	appendHandlingTest(scenario, name, withPGA, withSmallBlockDataBudget)
}

func init() {
	// The orderer is selected per block from the parent state's collect-tips flag, so flipping
	// the flag at runtime switches between FIFO and PGA without a restart.
	name := "PGACollectTipsToggle"
	scenario := func(env *systest.Env) {
		arbOwnerPublic, err := precompilesgen.NewArbOwnerPublic(types.ArbOwnerPublicAddress, env.L2.Client)
		env.Require(err)
		callOpts := &bind.CallOpts{Context: env.Ctx}
		infraFeeAccount, err := arbOwnerPublic.GetInfraFeeAccount(callOpts)
		env.Require(err)
		env.Equal(common.Address{}, infraFeeAccount, "an infra fee account would take a share of the network fees")
		feeAccount, err := arbOwnerPublic.GetNetworkFeeAccount(callOpts)
		env.Require(err)

		fifoBurst := func(phase string) {
			bids := []*pgaBid{
				newPGABid(env, "Bidder0", 5, 0, withLabel(phase+" tip 5")),
				newPGABid(env, "Bidder1", 11, 1, withLabel(phase+" tip 11")),
				newPGABid(env, "Bidder2", 23, 2, withLabel(phase+" tip 23")),
			}
			enqueueAndSequence(env, bids)
			requireIncluded(env, bids)
			block := requireSameBlock(env, bids)
			requireBlockOrder(env, bids)
			// The fee credit is basefee-only, so a charged tip hidden from the receipt still fails.
			baseFee := env.L2.HeaderByNumber(block).BaseFee
			wantCredit := new(big.Int)
			for _, bid := range bids {
				requirePaidTip(env, bid.receipt, baseFee, 0)
				computeGas := new(big.Int).SetUint64(bid.receipt.GasUsed - bid.receipt.GasUsedForL1)
				wantCredit.Add(wantCredit, new(big.Int).Mul(baseFee, computeGas))
			}
			before := env.L2.BalanceAtBlock(feeAccount, new(big.Int).Sub(block, common.Big1))
			after := env.L2.BalanceAtBlock(feeAccount, block)
			env.EqualBig(wantCredit, new(big.Int).Sub(after, before), "%s network fee credit", phase)
		}

		fifoBurst("tips off")

		setCollectTips(env, true)
		bids := []*pgaBid{
			newPGABid(env, "Bidder0", 5, 2, withLabel("tips on tip 5")),
			newPGABid(env, "Bidder1", 11, 1, withLabel("tips on tip 11")),
			newPGABid(env, "Bidder2", 23, 0, withLabel("tips on tip 23")),
		}
		enqueueAndSequence(env, bids)
		requireIncluded(env, bids)
		block := requireSameBlock(env, bids)
		requireBlockOrder(env, bids)
		requirePaidTips(env, bids, env.L2.HeaderByNumber(block).BaseFee)

		setCollectTips(env, false)
		fifoBurst("tips off again")
	}
	appendHandlingTest(scenario, name, withPGA)
}

func init() {
	// The force-FIFO escape hatch keeps arrival order while the tips are still charged.
	name := "PGADangerousForceFIFO"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)

		bids := []*pgaBid{
			newPGABid(env, "Bidder0", 5, 0),
			newPGABid(env, "Bidder1", 11, 1),
			newPGABid(env, "Bidder2", 23, 2),
			newPGABid(env, "Bidder3", 47, 3),
		}
		enqueueAndSequence(env, bids)
		requireIncluded(env, bids)
		block := requireSameBlock(env, bids)
		requireBlockOrder(env, bids)
		requirePaidTips(env, bids, env.L2.HeaderByNumber(block).BaseFee)
	}
	appendHandlingTest(scenario, name, withFIFO)
}

func init() {
	// Tip collection cannot be enabled before ArbOS 60, so the version gate keeps the chain on
	// FIFO regardless of the PGA config.
	name := "PGAPreArbOS60StaysFIFO"
	scenario := func(env *systest.Env) {
		arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
		env.Require(err)
		opts := env.L2.TransactOpts("Owner")
		_, err = arbOwner.SetCollectTips(&opts, true)
		env.ErrorContains(err, vm.ErrExecutionReverted.Error(), "SetCollectTips must revert before ArbOS 60")

		bids := []*pgaBid{
			newPGABid(env, "Bidder0", 5, 0),
			newPGABid(env, "Bidder1", 11, 1),
			newPGABid(env, "Bidder2", 23, 2),
		}
		enqueueAndSequence(env, bids)
		requireIncluded(env, bids)
		block := requireSameBlock(env, bids)
		requireBlockOrder(env, bids)
		baseFee := env.L2.HeaderByNumber(block).BaseFee
		for _, bid := range bids {
			requirePaidTip(env, bid.receipt, baseFee, 0)
		}
	}
	appendHandlingTest(scenario, name, systest.WithArbOS(params.ArbosVersion_40), pgaExecConfig)
}
