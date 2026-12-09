// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package sequencer holds system tests for the sequencer's transaction ordering.
package sequencer

import (
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// The scenarios in this file cover the sequencer's transaction ordering under the priority gas
// auction. Each test enqueues a burst in a paused sequencer's queue so the burst is drained
// together when the sequencer resumes.

const (
	pgaMaxBlockSpeed  = time.Second
	pgaRoundsPerBlock = 2
	pgaQueueTimeout   = time.Minute

	smallBlockDataBudget = 2000
	// The filler's encoding adds 100 to 120 bytes to its calldata, so it fits the budget and
	// leaves less than a plain transfer tx (about 110 bytes) behind it.
	fillerDataLen = smallBlockDataBudget - 150
	// The calldata alone exceeds the budget, so the tx is oversized regardless of its encoding.
	oversizedDataLen = smallBlockDataBudget + 500
)

// pgaExecConfig tunes the sequencer for the PGA scenarios; withPGA pairs it with the ArbOS
// version whose tip collection activates the orderer.
var pgaExecConfig = systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
	c.Exec.Sequencer.MaxBlockSpeed = pgaMaxBlockSpeed
	c.Exec.Sequencer.QueueTimeout = pgaQueueTimeout
	c.Exec.Sequencer.NonceFailureCacheExpiry = time.Minute
	c.Exec.Sequencer.PGA.DangerousForceFIFO = false
	c.Exec.Sequencer.PGA.RoundsPerBlock = pgaRoundsPerBlock
})

// withPGA runs the sequencer with the auction orderer. The orderer only activates on a
// collect-tips chain, which each scenario enables through enableCollectTips.
var withPGA = systest.Compose(
	systest.MinArbOS(params.ArbosVersion_60),
	pgaExecConfig,
)

var withFIFO = systest.Compose(
	systest.MinArbOS(params.ArbosVersion_60),
	systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
		c.Exec.Sequencer.MaxBlockSpeed = pgaMaxBlockSpeed
		c.Exec.Sequencer.QueueTimeout = pgaQueueTimeout
		c.Exec.Sequencer.PGA.DangerousForceFIFO = true
	}),
)

var withThreeBlockTxCandidates = systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
	c.Exec.Sequencer.MaxBlockTxCandidates = 3
})

var withSmallBlockDataBudget = systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
	c.Exec.Sequencer.MaxTxDataSize = smallBlockDataBudget
})

// enableCollectTips flips the chain onto tip collection, which is what activates the PGA orderer.
func enableCollectTips(env *systest.Env) {
	setCollectTips(env, true)
}

func setCollectTips(env *systest.Env, collect bool) *types.Receipt {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	opts := env.L2.TransactOpts("Owner")
	return env.L2.Succeeds(arbOwner.SetCollectTips(&opts, collect))
}

// pinBaseFee raises the speed limit so the gas backlog never exceeds its tolerance, which
// keeps the basefee at the minimum.
func pinBaseFee(env *systest.Env) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	opts := env.L2.TransactOpts("Owner")
	env.L2.Succeeds(arbOwner.SetSpeedLimit(&opts, 1<<50))
}

func init() {
	name := "PGAHappyPath"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)

		bids := []*pgaBid{
			newPGABid(env, "Bidder0", 5, 4),
			newPGABid(env, "Bidder1", 11, 3),
			newPGABid(env, "Bidder2", 23, 2),
			newPGABid(env, "Bidder3", 47, 1),
			newPGABid(env, "Bidder4", 97, 0),
		}

		enqueueAndSequence(env, bids)
		requireIncluded(env, bids)
		block := requireSameBlock(env, bids)
		requireBlockOrder(env, bids)

		baseFee := env.L2.HeaderByNumber(block).BaseFee
		requirePaidTips(env, bids, baseFee)
		wantCredit := new(big.Int)
		for _, bid := range bids {
			// Both the basefee and the tip are charged on compute gas only; the poster
			// gas is paid to the L1 pricer funds pool.
			computeGas := new(big.Int).SetUint64(bid.receipt.GasUsed - bid.receipt.GasUsedForL1)
			price := new(big.Int).Add(baseFee, new(big.Int).SetUint64(bid.tip))
			wantCredit.Add(wantCredit, price.Mul(price, computeGas))
		}

		arbOwnerPublic, err := precompilesgen.NewArbOwnerPublic(types.ArbOwnerPublicAddress, env.L2.Client)
		env.Require(err)
		callOpts := env.L2.CallOpts()
		infraFeeAccount, err := arbOwnerPublic.GetInfraFeeAccount(callOpts)
		env.Require(err)
		env.Equal(common.Address{}, infraFeeAccount, "an infra fee account would take a share of the network fees")
		feeAccount, err := arbOwnerPublic.GetNetworkFeeAccount(callOpts)
		env.Require(err)
		before := env.L2.BalanceAtBlock(feeAccount, new(big.Int).Sub(block, common.Big1))
		after := env.L2.BalanceAtBlock(feeAccount, block)
		env.EqualBig(wantCredit, new(big.Int).Sub(after, before), "network fee account credit")
	}
	// The credit check also runs at ArbOS 60, the only version that refunds multi-gas out of the
	// network fee account.
	systest.Test(scenario, systest.Named(name), withPGA,
		systest.MatrixArbOS(params.ArbosVersion_60, params.MaxDebugArbosVersionSupported))
}

func init() {
	// Without tip collection the tips are neither paid nor used for ordering, so the auction
	// orderer stays off and the burst keeps its arrival order.
	name := "PGAInactiveWithoutCollectTips"
	scenario := func(env *systest.Env) {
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
		baseFee := env.L2.HeaderByNumber(block).BaseFee
		for _, bid := range bids {
			requirePaidTip(env, bid.receipt, baseFee, 0)
		}
	}
	systest.Test(scenario, systest.Named(name), withPGA)
}

func init() {
	name := "PGASameSenderNonceChain"
	testCases := []struct {
		suffix string
		tips   []uint64
	}{
		{"AscendingTips", []uint64{10, 20, 30}},
		{"DescendingTips", []uint64{30, 20, 10}},
		{"MixedTips", []uint64{20, 10, 30}},
	}
	for _, testCase := range testCases {
		scenario := func(env *systest.Env) {
			enableCollectTips(env)

			// Regardless of the tips, the transactions follow nonce order.
			bids := make([]*pgaBid, len(testCase.tips))
			for i, tip := range testCase.tips {
				opts := withLabel(fmt.Sprintf("nonce N+%d tip %d", i, tip))
				bids[i] = newPGABid(env, "Sender", tip, i, opts)
			}

			enqueueAndSequence(env, bids)
			requireIncluded(env, bids)
			block := requireSameBlock(env, bids)
			requireBlockOrder(env, bids)
			requirePaidTips(env, bids, env.L2.HeaderByNumber(block).BaseFee)
		}
		systest.Test(scenario, systest.Named(name+testCase.suffix), withPGA)
	}
}

func init() {
	// The successor is enqueued before its predecessor, so the drain has to hold it back until
	// the predecessor is included, then let it in behind it despite its higher tip.
	name := "PGASuccessorEnqueuedFirst"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)

		predecessor := newPGABid(env, "Sender", 10, 0, withLabel("nonce N tip 10"))
		successor := newPGABid(env, "Sender", 50, 1, withLabel("nonce N+1 tip 50"))
		bids := []*pgaBid{successor, predecessor}

		enqueueAndSequence(env, bids)
		requireIncluded(env, bids)
		block := requireSameBlock(env, bids)
		requireBlockOrder(env, bids)
		requirePaidTips(env, bids, env.L2.HeaderByNumber(block).BaseFee)
	}
	systest.Test(scenario, systest.Named(name), withPGA)
}

func init() {
	name := "PGATwoSenderNonceChains"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)

		bids := []*pgaBid{
			newPGABid(env, "A", 100, 0, withLabel("A1")),
			newPGABid(env, "B", 50, 1, withLabel("B1")),
			newPGABid(env, "A", 10, 3, withLabel("A2")),
			newPGABid(env, "B", 200, 2, withLabel("B2")),
		}

		enqueueAndSequence(env, bids)
		requireIncluded(env, bids)
		block := requireSameBlock(env, bids)
		requireBlockOrder(env, bids)
		requirePaidTips(env, bids, env.L2.HeaderByNumber(block).BaseFee)
	}
	systest.Test(scenario, systest.Named(name), withPGA)
}

func init() {
	name := "PGATieBreakArrivalOrder"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)

		// Equal tips keep their arrival order, and the reordered higher bid shows the auction ran.
		bids := []*pgaBid{
			newPGABid(env, "Bidder0", 7, 1, withLabel("arrival 0 tip 7")),
			newPGABid(env, "Bidder1", 7, 2, withLabel("arrival 1 tip 7")),
			newPGABid(env, "Bidder2", 9, 0, withLabel("arrival 2 tip 9")),
			newPGABid(env, "Bidder3", 7, 3, withLabel("arrival 3 tip 7")),
		}

		enqueueAndSequence(env, bids)
		requireIncluded(env, bids)
		requireSameBlock(env, bids)
		requireBlockOrder(env, bids)
	}
	systest.Test(scenario, systest.Named(name), withPGA)
}

func init() {
	name := "PGAEffectiveTipNotNominalTip"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)
		pinBaseFee(env)

		baseFee := currentBaseFee(env)

		// Priority is the effective tip, min(maxPriorityFee, maxFee - baseFee), for
		// dynamic-fee txs and gasPrice - baseFee for legacy txs.
		bids := []*pgaBid{
			newPGABid(env, "Capped", 10, 2,
				withLabel("capped dynamic"),
				withTipCap(big.NewInt(1000)),
				withFeeCap(new(big.Int).Add(baseFee, big.NewInt(10)))),
			newPGABid(env, "Generous", 50, 0, withLabel("generous dynamic")),
			newPGABid(env, "Legacy", 30, 1,
				withLabel("legacy"),
				withGasPrice(new(big.Int).Add(baseFee, big.NewInt(30)))),
		}

		enqueueAndSequence(env, bids)
		requireIncluded(env, bids)
		block := requireSameBlock(env, bids)
		blockBaseFee := env.L2.HeaderByNumber(block).BaseFee
		env.EqualBig(baseFee, blockBaseFee, "the basefee moved, so the effective tips no longer hold")
		requireBlockOrder(env, bids)
		requirePaidTips(env, bids, blockBaseFee)
	}
	systest.Test(scenario, systest.Named(name), withPGA)
}

func init() {
	name := "PGASameNonceFeeBumpWins"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)
		requirePGAAdmission(env)

		first := newPGABid(env, "Sender", 5, notIncluded)
		replacement := newPGABid(env, "Sender", 50, 0,
			withLabel("replacement"),
			withNonce(first.tx.Nonce()),
			withFeeCap(new(big.Int).Mul(first.tx.GasFeeCap(), big.NewInt(2))))

		enqueueAndSequence(env, []*pgaBid{first, replacement})
		env.ErrorContains(first.seqResult, core.ErrNonceTooLow.Error(), "losing tx %s", first.label)
		requireIncluded(env, []*pgaBid{replacement})
		requirePaidTips(env, []*pgaBid{replacement}, env.L2.HeaderByNumber(replacement.receipt.BlockNumber).BaseFee)
		requireNoReceipt(env, first)
	}
	systest.Test(scenario, systest.Named(name), withPGA)
}

func init() {
	testCases := []struct {
		name     string
		ordering systest.TestOption
		second   func(env *systest.Env, first *pgaBid) *pgaBid
		wantErr  error
	}{
		{
			name:     "SameTxResubmissionRejected",
			ordering: withFIFO,
			second: func(env *systest.Env, first *pgaBid) *pgaBid {
				return &pgaBid{sender: first.sender, tip: first.tip, label: "resubmission", wantPos: notIncluded, tx: first.tx}
			},
			wantErr: txpool.ErrAlreadyKnown,
		},
		{
			name:     "FIFOSameNonceRejected",
			ordering: withFIFO,
			second: func(env *systest.Env, first *pgaBid) *pgaBid {
				return newPGABid(env, "Sender", 50, notIncluded, withNonce(first.tx.Nonce()))
			},
			wantErr: txpool.ErrReplaceUnderpriced,
		},
		{
			name:     "PGASameNonceUnderpricedReplacementRejected",
			ordering: withPGA,
			second: func(env *systest.Env, first *pgaBid) *pgaBid {
				requirePGAAdmission(env)
				return newPGABid(env, "Sender", 50, notIncluded, withNonce(first.tx.Nonce()), withFeeCap(first.tx.GasFeeCap()))
			},
			wantErr: txpool.ErrReplaceUnderpriced,
		},
	}
	for _, testCase := range testCases {
		scenario := func(env *systest.Env) {
			enableCollectTips(env)

			first := newPGABid(env, "Sender", 5, 0)
			second := testCase.second(env, first)

			enqueueAndSequence(env, []*pgaBid{first}, func() { rejectWhileParked(env, second) })
			env.ErrorContains(second.seqResult, testCase.wantErr.Error(), "rejected tx %s", second.label)
			requireIncluded(env, []*pgaBid{first})
			requirePaidTips(env, []*pgaBid{first}, env.L2.HeaderByNumber(first.receipt.BlockNumber).BaseFee)
			if second.tx.Hash() != first.tx.Hash() {
				requireNoReceipt(env, second)
			}
		}
		systest.Test(scenario, systest.Named(testCase.name), testCase.ordering)
	}
}

func init() {
	// Five bidders are enqueued, highest tip last, under a three-candidate cap. Round one
	// auctions only the first three drained, and the rest joins at the round boundary, so the
	// top tip lands fourth.
	name := "PGAMaxBlockTxCandidatesCapsAuction"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)

		bids := []*pgaBid{
			// First round
			newPGABid(env, "Bidder0", 5, 2),
			newPGABid(env, "Bidder1", 11, 1),
			newPGABid(env, "Bidder2", 23, 0),
			// Second round
			newPGABid(env, "Bidder3", 47, 4),
			newPGABid(env, "Bidder4", 97, 3),
		}

		enqueueAndSequence(env, bids)
		requireIncluded(env, bids)
		requireSameBlock(env, bids)
		requireBlockOrder(env, bids)
	}
	systest.Test(scenario, systest.Named(name), withPGA, withThreeBlockTxCandidates)
}

// pushedBackBurst is a burst of three transactions: filler, lowCap, and rival. The filler alone
// fills the first block. The second block runs at a higher basefee, so lowCap is either dropped
// or loses priority to rival.
type pushedBackBurst struct {
	filler *pgaBid
	lowCap *pgaBid
	rival  *pgaBid

	// baseFee is the burst block's basefee; the block after it uses baseFee + minBaseFeeAdd.
	baseFee       *big.Int
	minBaseFeeAdd uint64
	raiseBlock    *big.Int
}

func (b *pushedBackBurst) bids() []*pgaBid {
	return []*pgaBid{b.filler, b.lowCap, b.rival}
}

func (b *pushedBackBurst) raisedBaseFee() *big.Int {
	return new(big.Int).Add(b.baseFee, new(big.Int).SetUint64(b.minBaseFeeAdd))
}

// signPushedBackBurst signs the burst against the current basefee, then raises the minimum
// basefee. A block's header takes the basefee stored by the previous block's start, so the raise
// only reaches the header two blocks later. The burst block, which must come right after the
// owner tx's block, still runs at the old basefee, and the pushed-back txs land at the new one.
func signPushedBackBurst(env *systest.Env, minBaseFeeAdd uint64, lowCapPos int) *pushedBackBurst {
	pinBaseFee(env)
	baseFee := currentBaseFee(env)
	burst := &pushedBackBurst{baseFee: baseFee, minBaseFeeAdd: minBaseFeeAdd}

	// The filler lands in its own block, so its position does not collide with the rival's.
	burst.filler = newPGABid(env, "Filler", 500, 0, withDataLen(fillerDataLen))
	burst.lowCap = newPGABid(env, "LowCap", 40, lowCapPos, withFeeCap(new(big.Int).Add(baseFee, big.NewInt(40))))
	burst.rival = newPGABid(env, "Rival", 30, 0)

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	opts := env.L2.TransactOpts("Owner")
	burst.raiseBlock = env.L2.Succeeds(arbOwner.SetMinimumL2BaseFee(&opts, burst.raisedBaseFee())).BlockNumber
	return burst
}

func (b *pushedBackBurst) requireFillerBlock(env *systest.Env) *big.Int {
	filler := b.filler.receipt
	txCount, err := env.L2.Client.TransactionCount(env.Ctx, filler.BlockHash)
	env.Require(err, "TransactionCount")
	// The block holds the internal start-block tx and the filler.
	env.Equal(uint(2), txCount, "filler block tx count")
	env.EqualBig(new(big.Int).Add(b.raiseBlock, common.Big1), filler.BlockNumber, "filler block does not follow the min basefee raise")
	env.EqualBig(b.baseFee, env.L2.HeaderByNumber(filler.BlockNumber).BaseFee, "filler block basefee")
	return filler.BlockNumber
}

func init() {
	// A tx pushed back to the next block, where the basefee is higher, has its priority
	// recomputed against the new basefee, so a rival it outbid at arrival now precedes it.
	name := "PGAPushedBackTxReKeyedOnBaseFeeChange"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)
		burst := signPushedBackBurst(env, 20, 1)
		bids := burst.bids()

		enqueueAndSequence(env, bids)
		requireIncluded(env, bids)
		fillerBlock := burst.requireFillerBlock(env)

		pushedBack := []*pgaBid{burst.lowCap, burst.rival}
		secondBlock := requireSameBlock(env, pushedBack)
		env.True(secondBlock.Cmp(fillerBlock) > 0, "pushed-back txs landed in block %v, before block %v", secondBlock, fillerBlock)
		newBaseFee := burst.raisedBaseFee()
		env.EqualBig(newBaseFee, env.L2.HeaderByNumber(secondBlock).BaseFee, "second block basefee")
		requireBlockOrder(env, pushedBack)
		requirePaidTip(env, burst.lowCap.receipt, newBaseFee, burst.lowCap.tip-burst.minBaseFeeAdd)
		requirePaidTip(env, burst.rival.receipt, newBaseFee, burst.rival.tip)
	}
	systest.Test(scenario, systest.Named(name), withPGA, withSmallBlockDataBudget)
}

func init() {
	// The drop happens in the drain's fee cap validation, which runs under either orderer.
	name := "PGAPushedBackTxDroppedOnBaseFeeChange"
	scenario := func(env *systest.Env) {
		enableCollectTips(env)
		burst := signPushedBackBurst(env, 50, notIncluded)

		enqueueAndSequence(env, burst.bids())
		env.ErrorContains(burst.lowCap.seqResult, core.ErrFeeCapTooLow.Error(), "low cap tx")
		requireIncluded(env, []*pgaBid{burst.filler, burst.rival})
		fillerBlock := burst.requireFillerBlock(env)

		rival := burst.rival.receipt
		env.True(rival.BlockNumber.Cmp(fillerBlock) > 0, "rival landed in block %v, before block %v", rival.BlockNumber, fillerBlock)
		newBaseFee := burst.raisedBaseFee()
		env.EqualBig(newBaseFee, env.L2.HeaderByNumber(rival.BlockNumber).BaseFee, "rival block basefee")
		requirePaidTip(env, rival, newBaseFee, burst.rival.tip)
		requireNoReceipt(env, burst.lowCap)
	}
	systest.Test(scenario, systest.Named(name), withPGA, withSmallBlockDataBudget)
}

func currentBaseFee(env *systest.Env) *big.Int {
	return env.L2.HeaderByNumber(nil).BaseFee
}
