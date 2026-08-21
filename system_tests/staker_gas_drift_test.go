// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// race detection makes things slow and miss timeouts
//go:build !race

package arbtest

import (
	"bytes"
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbnode/dataposter/storage"
	"github.com/offchainlabs/nitro/arbnode/parent"
	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/solgen/go/rollup_legacy_gen"
	"github.com/offchainlabs/nitro/solgen/go/upgrade_executorgen"
	"github.com/offchainlabs/nitro/staker"
	"github.com/offchainlabs/nitro/staker/legacy"
	"github.com/offchainlabs/nitro/staker/validatorwallet"
	"github.com/offchainlabs/nitro/util"
	"github.com/offchainlabs/nitro/validator/server_common"
	"github.com/offchainlabs/nitro/validator/valnode"
)

// These tests turn the CI race from PR #625 into a scripted experiment. An EOA
// validator wallet's gas allowance is estimate + extra margin, and the
// estimate is a snapshot: a batch poster transaction landing between the
// staker's estimate and its execution changes what the same stakeOnNewNode
// call costs (observed drift on the Glamsterdam L1: ~3.6k gas). HoldMining
// freezes L1 block production so the test - not a timer - decides whether a
// batch lands in that gap. External-only: the in-process L1 mines
// per-transaction and cannot hold the pool.

// What lands in the estimate-to-execution gap.
const (
	gapNone       = "none"        // nothing: the ledger is identical at both ends
	gapEmptyBlock = "empty-block" // one empty block: isolates chain-height effects
	gapBatch      = "batch"       // a batch poster tx in its own block, as on CI
)

// Nothing in the gap, zero margin: nothing moves between estimate and
// execution, so the staker tx must succeed even with no spare gas.
func TestStakerGasDriftNoBatchZeroMargin(t *testing.T) {
	stakerGasDriftTestImpl(t, true, gapNone, 0)
}

// An empty block in the gap, zero margin: distinguishes drift caused by chain
// height advancing from drift caused by the batch's state changes.
func TestStakerGasDriftEmptyBlockZeroMargin(t *testing.T) {
	stakerGasDriftTestImpl(t, true, gapEmptyBlock, 0)
}

// A batch lands in the gap, zero margin: the drift is measured directly
// (post-batch estimate minus pre-batch allowance) and the outcome must match
// its sign - starve on positive drift, succeed otherwise.
func TestStakerGasDriftBatchZeroMargin(t *testing.T) {
	stakerGasDriftTestImpl(t, true, gapBatch, 0)
}

// A batch lands in the gap, production margin: the standard ExtraGas must
// absorb any drift, validating the margin the staker tests were fixed to use.
func TestStakerGasDriftBatchProductionMargin(t *testing.T) {
	stakerGasDriftTestImpl(t, true, gapBatch, legacystaker.TestL1ValidatorConfig.ExtraGas)
}

// Same as TestStakerGasDriftBatchZeroMargin but measuring a steady-state
// stakeOnNewNode instead of the first stake, as the two shapes drift
// differently.
func TestStakerGasDriftBatchZeroMarginSteadyState(t *testing.T) {
	stakerGasDriftTestImpl(t, false, gapBatch, 0)
}

// firstStake selects which staker action gets measured: the very first one
// (newStakeOnNewNode: deposit plus assertion, creating the staker's contract
// records) or a later steady-state one (stakeOnNewNode). The first-stake shape
// matches the allowance observed in the CI failure this test reproduces.
func stakerGasDriftTestImpl(t *testing.T, firstStake bool, gapKind string, extraGas uint64) {
	ctx, cancelCtx := context.WithCancel(context.Background())
	defer cancelCtx()

	var transferGas = util.NormalizeL2GasForL1GasInitial(800_000, params.GWei) // include room for aggregator L1 costs
	builder := NewNodeBuilder(ctx).DefaultConfig(t, true).WithPreBoldDeployment().DontParalellise()
	builder.nodeConfig.MessageExtraction.Enable = false
	builder.L2Info = NewBlockChainTestInfo(
		t,
		types.NewArbitrumSigner(types.NewLondonSigner(builder.chainConfig.ChainID)), big.NewInt(l2pricing.InitialBaseFeeWei*2),
		transferGas,
	)

	// For now validation only works with HashScheme set
	builder.RequireScheme(t, rawdb.HashScheme)

	builder.nodeConfig.BatchPoster.MaxDelay = -1000 * time.Hour // post immediately
	cleanup := builder.Build(t)
	defer cleanup()
	mining := builder.L1.ExternalL1Mining

	l2node := builder.L2.ConsensusNode
	execNode := builder.L2.ExecNode

	builder.BridgeBalance(t, "Faucet", big.NewInt(1).Mul(big.NewInt(params.Ether), big.NewInt(10000)))

	deployAuth := builder.L1Info.GetDefaultTransactOpts("RollupOwner", ctx)

	balance := big.NewInt(params.Ether)
	balance.Mul(balance, big.NewInt(100))
	builder.L1.TransferBalance(t, "Faucet", "Validator", balance, builder.L1Info)
	l1auth := builder.L1Info.GetDefaultTransactOpts("Validator", ctx)

	upgradeExecutor, err := upgrade_executorgen.NewUpgradeExecutor(l2node.DeployInfo.UpgradeExecutor, builder.L1.Client)
	Require(t, err, "unable to bind upgrade executor")
	rollupABI, err := abi.JSON(strings.NewReader(rollup_legacy_gen.RollupAdminLogicABI))
	Require(t, err, "unable to parse rollup ABI")

	setMinAssertPeriodCalldata, err := rollupABI.Pack("setMinimumAssertionPeriod", big.NewInt(1))
	Require(t, err, "unable to generate setMinimumAssertionPeriod calldata")
	tx, err := upgradeExecutor.ExecuteCall(&deployAuth, l2node.DeployInfo.Rollup, setMinAssertPeriodCalldata)
	Require(t, err, "unable to set minimum assertion period")
	_, err = builder.L1.EnsureTxSucceeded(tx)
	Require(t, err)

	setValidatorCalldata, err := rollupABI.Pack("setValidator", []common.Address{l1auth.From}, []bool{true})
	Require(t, err, "unable to generate setValidator calldata")
	tx, err = upgradeExecutor.ExecuteCall(&deployAuth, l2node.DeployInfo.Rollup, setValidatorCalldata)
	Require(t, err, "unable to set validators")
	_, err = builder.L1.EnsureTxSucceeded(tx)
	Require(t, err)

	valConfig := legacystaker.TestL1ValidatorConfig
	valConfig.Strategy = "MakeNodes"
	valConfig.ExtraGas = extraGas
	parentChainID, err := builder.L1.Client.ChainID(ctx)
	Require(t, err)
	dp, err := arbnode.StakerDataposter(
		ctx,
		rawdb.NewTable(l2node.ConsensusDB, storage.StakerPrefix),
		l2node.L1Reader,
		&l1auth, NewCommonConfigFetcher(arbnode.ConfigDefaultL1NonSequencerTest()),
		nil,
		parent.NewParentChain(ctx, parentChainID, l2node.L1Reader),
	)
	Require(t, err)
	valWallet, err := validatorwallet.NewEOA(dp, l2node.L1Reader.Client(), func() uint64 { return extraGas })
	Require(t, err)

	_, valStack := createTestValidationNode(t, ctx, &valnode.TestValidationConfig)
	blockValidatorConfig := staker.TestBlockValidatorConfig
	locator, err := server_common.NewMachineLocator(valnode.TestValidationConfig.Wasm.RootPath)
	Require(t, err)
	pcds := l2node.GetParentChainDataSource()
	stateless, err := staker.NewStatelessBlockValidator(
		pcds,
		pcds,
		l2node.TxStreamer,
		execNode,
		l2node.ConsensusDB,
		nil,
		StaticFetcherFrom(t, &blockValidatorConfig),
		valStack,
		locator.LatestWasmModuleRoot(),
	)
	Require(t, err)
	Require(t, stateless.Start(ctx))
	driftStaker, err := legacystaker.NewStaker(
		l2node.L1Reader,
		valWallet,
		bind.CallOpts{},
		func() *legacystaker.L1ValidatorConfig { return &valConfig },
		nil,
		stateless,
		nil,
		nil,
		l2node.DeployInfo.ValidatorUtils,
		l2node.DeployInfo.Rollup,
		pcds,
		l2node.TxStreamer,
		pcds,
		nil,
	)
	Require(t, err)
	Require(t, driftStaker.Initialize(ctx))
	Require(t, valWallet.Initialize(ctx))

	rollupUser, err := rollup_legacy_gen.NewRollupUserLogic(l2node.DeployInfo.Rollup, builder.L1.Client)
	Require(t, err)

	builder.L2Info.GenerateAccount("DriftUser")
	batchCount := func() uint64 {
		count, err := l2node.InboxTracker.GetBatchCount()
		Require(t, err)
		return count
	}
	// Sends one L2 transfer and waits for the resulting batch to land on the
	// (unheld) L1, so every batch after it is one the test explicitly asked for.
	sendTrafficAndWaitForBatch := func() {
		before := batchCount()
		builder.L2.TransferBalance(t, "Faucet", "DriftUser", big.NewInt(1e12), builder.L2Info)
		pollUntil(t, ctx, 60*time.Second, 100*time.Millisecond, "batch posted", func() bool {
			return batchCount() > before
		})
	}
	// Acts once, retrying the staker's transient "waiting for..." conditions.
	act := func() *types.Transaction {
		for {
			tx, err := driftStaker.Act(ctx)
			if err != nil && strings.Contains(err.Error(), "waiting") {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			Require(t, err)
			return tx
		}
	}

	// Prime: give the staker something to assert. In steady-state mode, also
	// let it act until it is staked and fully settled (nothing left to do), so
	// the next action after fresh traffic is exactly one assertion creation.
	sendTrafficAndWaitForBatch()
	if !firstStake {
		nilStreak := 0
		pollUntil(t, ctx, 3*time.Minute, 100*time.Millisecond, "staker staked and settled", func() bool {
			if tx := act(); tx != nil {
				_, err := builder.L1.EnsureTxSucceeded(tx)
				Require(t, err)
				nilStreak = 0
				return false
			}
			nilStreak++
			latestStaked, err := rollupUser.LatestStakedNode(&bind.CallOpts{Context: ctx}, l1auth.From)
			Require(t, err)
			return nilStreak >= 3 && latestStaked > 0
		})

		// New L2 state for the staker to assert, batched before the freeze.
		sendTrafficAndWaitForBatch()
	}

	// Freeze L1 block production. Everything submitted from here queues up;
	// gas estimates run against "latest", which excludes the queue.
	mining.HoldMining()
	if gapKind == gapBatch {
		// Slip a batch into the gap: L2 still sequences while L1 is frozen, so
		// the batch poster submits its L1 tx, which is held.
		builder.L2.TransferBalance(t, "Faucet", "DriftUser", big.NewInt(1e12), builder.L2Info)
		pollUntil(t, ctx, 60*time.Second, 100*time.Millisecond, "batch poster tx held", func() bool {
			for _, held := range mining.HeldTransactions() {
				if held.To() != nil && *held.To() == l2node.DeployInfo.SequencerInbox {
					return true
				}
			}
			return false
		})
	}

	// Capture the staker's next action. Its estimate prices the frozen
	// pre-batch ledger; its tx queues behind the batch (if any).
	var stakerTx *types.Transaction
	pollUntil(t, ctx, 3*time.Minute, 100*time.Millisecond, "staker assertion creation", func() bool {
		stakerTx = act()
		return stakerTx != nil
	})
	// The concrete RollupUserLogic ABI: the abstract one lacks newStakeOnNewNode.
	userABI, err := rollup_legacy_gen.RollupUserLogicMetaData.GetAbi()
	Require(t, err)
	wantMethod := "stakeOnNewNode"
	if firstStake {
		wantMethod = "newStakeOnNewNode"
	}
	method, ok := userABI.Methods[wantMethod]
	if !ok {
		t.Fatalf("method %s not in RollupUserLogic ABI", wantMethod)
	}
	wantSelector := method.ID
	if len(stakerTx.Data()) < 4 || !bytes.Equal(stakerTx.Data()[:4], wantSelector) {
		t.Fatalf("captured staker tx %s is not %s (selector %x)", stakerTx.Hash(), wantMethod, stakerTx.Data()[:min(4, len(stakerTx.Data()))])
	}
	// The staged gap must contain exactly what the arm asked for: the batch
	// poster txs (arm-dependent) and the staker tx last.
	held := mining.HeldTransactions()
	if len(held) == 0 || held[len(held)-1].Hash() != stakerTx.Hash() {
		t.Fatalf("staker tx is not the last held tx (%d held)", len(held))
	}
	batchTxHashes := make(map[common.Hash]struct{})
	for _, tx := range held[:len(held)-1] {
		if tx.To() != nil && *tx.To() == l2node.DeployInfo.SequencerInbox {
			batchTxHashes[tx.Hash()] = struct{}{}
			continue
		}
		t.Fatalf("unexpected non-batch tx %s held before the staker tx", tx.Hash())
	}
	if (gapKind == gapBatch) == (len(batchTxHashes) == 0) {
		t.Fatalf("held batch txs = %d, gapKind = %s", len(batchTxHashes), gapKind)
	}

	stakerCallMsg := ethereum.CallMsg{
		From:  l1auth.From,
		To:    stakerTx.To(),
		Value: stakerTx.Value(),
		Data:  stakerTx.Data(),
	}
	var gapDrift int64
	if gapKind != gapNone {
		// Mirror the CI layout: the gap's content lands in its own block first,
		// the staker tx in a later one. ReleaseMining's forced inclusion then
		// finds any already-mined txs stale and falls back to pool selection,
		// which mines the remaining staker tx.
		Require(t, mining.CommitTransactions(ctx, held[:len(held)-1]))
		// The gap content is mined, the staker tx is not: re-pricing the exact
		// call now measures the drift directly, before the outcome does.
		postEstimate, err := builder.L1.Client.EstimateGas(ctx, stakerCallMsg)
		Require(t, err, "post-gap pre-staker estimate")
		// #nosec G115
		gapDrift = int64(postEstimate) - int64(stakerTx.Gas())
		t.Logf("gap drift: pre-gap allowance=%d post-gap estimate=%d drift=%+d (gapKind=%s)", stakerTx.Gas(), postEstimate, gapDrift, gapKind)
	}
	Require(t, mining.ReleaseMining(ctx))

	receipt, err := WaitForTx(ctx, builder.L1.Client, stakerTx.Hash(), 30*time.Second)
	Require(t, err)
	// The staged order must have held: every batch tx executed before the
	// staker tx (replacements share the position of their original).
	for batchTxHash := range batchTxHashes {
		batchReceipt, err := builder.L1.Client.TransactionReceipt(ctx, batchTxHash)
		if err != nil {
			// A replaced original never lands; its replacement is also in the map.
			continue
		}
		if batchReceipt.Status != types.ReceiptStatusSuccessful {
			t.Fatalf("batch tx %s failed", batchTxHash)
		}
		if batchReceipt.BlockNumber.Cmp(receipt.BlockNumber) > 0 ||
			(batchReceipt.BlockNumber.Cmp(receipt.BlockNumber) == 0 && batchReceipt.TransactionIndex > receipt.TransactionIndex) {
			t.Fatalf("batch tx %s executed after the staker tx", batchTxHash)
		}
	}

	reEstimate, reEstimateErr := builder.L1.Client.EstimateGas(ctx, stakerCallMsg)
	t.Logf("staker tx %s: allowance=%d used=%d status=%d reEstimateNow=%d (err=%v) gapKind=%s extraGas=%d",
		stakerTx.Hash(), stakerTx.Gas(), receipt.GasUsed, receipt.Status, reEstimate, reEstimateErr, gapKind, extraGas)

	if gapKind != gapNone && extraGas == 0 {
		// The outcome must match the measured drift. A positive drift means the
		// pre-batch allowance is below the post-batch requirement, so the tx
		// must starve with the starvation signature: failed, gas left over (the
		// EVM's 63/64 rule strands ~1/64 in the outer frame when an inner call
		// runs dry). Zero or negative drift means the batch did not raise the
		// call's price and the tx must succeed. The sign is a property of the
		// L1's gas rules and the ledger, not of this test: the CI incident this
		// reproduces the mechanics of (PR #625) measured +3,646 on its state.
		if gapDrift > 0 {
			if receipt.Status != types.ReceiptStatusFailed {
				t.Fatalf("drift %+d but the staker tx did not starve (status %d)", gapDrift, receipt.Status)
			}
			if receipt.GasUsed >= stakerTx.Gas() {
				t.Fatalf("expected gas left over (63/64 rule), used %d of %d", receipt.GasUsed, stakerTx.Gas())
			}
		} else {
			if receipt.Status != types.ReceiptStatusSuccessful {
				t.Fatalf("drift %+d but the staker tx failed (used %d of %d)", gapDrift, receipt.GasUsed, stakerTx.Gas())
			}
		}
	} else {
		if receipt.Status != types.ReceiptStatusSuccessful {
			t.Fatalf("expected the staker tx to succeed, got status %d (used %d of %d)", receipt.Status, receipt.GasUsed, stakerTx.Gas())
		}
	}
}
