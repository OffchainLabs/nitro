// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// these tests seems to consume too much memory with race detection
// Test randomly fails with L1 gas price estimate should tend toward the basefee
// so skipping locally, but running on CI
//go:build !race && cionly

package arbtest

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbcompress"
	"github.com/offchainlabs/nitro/arbos/l1pricing"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/colors"
)

func TestSequencerFeePaid(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true).WithDatabase(rawdb.DBPebble)
	cleanup := builder.Build(t)
	defer cleanup()

	version := builder.L2.ExecNode.ArbInterface.BlockChain().Config().ArbitrumChainParams.InitialArbOSVersion
	callOpts := builder.L2Info.GetDefaultCallOpts("Owner", ctx)

	// get the network fee account
	arbOwnerPublic, err := precompilesgen.NewArbOwnerPublic(common.HexToAddress("0x6b"), builder.L2.Client)
	Require(t, err, "failed to deploy contract")
	arbGasInfo, err := precompilesgen.NewArbGasInfo(common.HexToAddress("0x6c"), builder.L2.Client)
	Require(t, err, "failed to deploy contract")
	arbDebug, err := precompilesgen.NewArbDebug(common.HexToAddress("0xff"), builder.L2.Client)
	Require(t, err, "failed to deploy contract")
	networkFeeAccount, err := arbOwnerPublic.GetNetworkFeeAccount(callOpts)
	Require(t, err, "could not get the network fee account")

	l1Estimate, err := arbGasInfo.GetL1BaseFeeEstimate(callOpts)
	Require(t, err)

	l1EstimateThroughGetL1GasPriceEstimate, err := arbGasInfo.GetL1GasPriceEstimate(callOpts)
	Require(t, err)
	if !arbmath.BigEquals(l1Estimate, l1EstimateThroughGetL1GasPriceEstimate) {
		Fatal(t, "GetL1BaseFeeEstimate and GetL1GasPriceEstimate should return the same value")
	}

	baseFee := builder.L2.GetBaseFee(t)
	builder.L2Info.GasPrice = baseFee

	// Returns the tip the network fee account received for the tx.
	testFees := func(tip uint64) *big.Int {
		tipCap := arbmath.BigMulByUint(baseFee, tip)
		txOpts := builder.L2Info.GetDefaultTransactOpts("Faucet", ctx)
		txOpts.GasTipCap = tipCap

		networkBefore := builder.L2.GetBalance(t, networkFeeAccount)

		tx, err := arbDebug.Events(&txOpts, true, [32]byte{})
		Require(t, err)
		receipt, err := builder.L2.EnsureTxSucceeded(tx)
		Require(t, err)
		header, err := builder.L2.Client.HeaderByHash(ctx, receipt.BlockHash)
		Require(t, err)

		networkAfter := builder.L2.GetBalance(t, networkFeeAccount)

		// The effective gas price is the block's base fee plus the tip, or the
		// base fee alone when ArbOS drops tips. The poster's data cost is
		// converted into gas at that price.
		paidPrice := receipt.EffectiveGasPrice
		tipPerGas := arbmath.BigSub(paidPrice, header.BaseFee)
		l1Charge := arbmath.BigMulByUint(paidPrice, receipt.GasUsedForL1)

		// the network should receive
		//     1. compute costs
		//     2. tip on the compute costs
		//     3. tip on the data costs
		networkRevenue := arbmath.BigSub(networkAfter, networkBefore)
		gasUsedForL2 := receipt.GasUsed - receipt.GasUsedForL1
		feePaidForL2 := arbmath.BigMulByUint(paidPrice, gasUsedForL2)
		tipPaidOnL1 := arbmath.BigMulByUint(tipPerGas, receipt.GasUsedForL1)
		if !arbmath.BigEquals(networkRevenue, arbmath.BigAdd(feePaidForL2, tipPaidOnL1)) {
			Fatal(t, "network didn't receive expected payment", networkRevenue, feePaidForL2, tipPaidOnL1)
		}
		tipPaidToNet := arbmath.BigMulByUint(tipPerGas, receipt.GasUsed)

		txSize := compressedTxSize(t, tx)
		l1GasBought := arbmath.BigDiv(l1Charge, l1Estimate).Uint64()
		l1ChargeExpected := arbmath.BigMulByUint(l1Estimate, txSize*params.TxDataNonZeroGasEIP2028)
		// L1 gas can only be charged in terms of L2 gas, so subtract off any rounding error from the expected value
		l1ChargeExpected.Sub(l1ChargeExpected, new(big.Int).Mod(l1ChargeExpected, paidPrice))

		colors.PrintBlue("bytes ", l1GasBought/params.TxDataNonZeroGasEIP2028, txSize)

		if !arbmath.BigEquals(l1Charge, l1ChargeExpected) {
			Fatal(t, "the sequencer's future revenue does not match its costs", l1Charge, l1ChargeExpected)
		}
		return tipPaidToNet
	}

	// ArbOS 9 always collects tips, 10 through 59 always drop them, and 60 on
	// collect them when the chain owner enables it, which Build does.
	collectsTips := version == params.ArbosVersion_9 || version >= params.ArbosVersion_60

	if tip0 := testFees(0); tip0.Sign() != 0 {
		Fatal(t, "nonzero tip", tip0)
	}
	if tip3 := testFees(3); (tip3.Sign() != 0) != collectsTips {
		Fatal(t, "tip collection mismatch at ArbOS", version, "collects tips", collectsTips, "got tip", tip3)
	}
}

func testSequencerPriceAdjustsFrom(t *testing.T, initialEstimate uint64) {
	_ = os.Mkdir("test-data", 0766)
	path := filepath.Join("test-data", fmt.Sprintf("testSequencerPriceAdjustsFrom%v.csv", initialEstimate))

	f, err := os.Create(path)
	Require(t, err)
	defer func() { Require(t, f.Close()) }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true).WithDatabase(rawdb.DBPebble)
	builder.nodeConfig.DelayedSequencer.FinalizeDistance = 1
	cleanup := builder.Build(t)
	defer cleanup()

	// On-demand L1 block production can produce blocks in the future, so avoid
	// the batch poster treating the transactions as future-dated.
	builder.nodeConfig.BatchPoster.MaxDelay = -time.Hour

	ownerAuth := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)

	// make ownerAuth a chain owner
	arbdebug, err := precompilesgen.NewArbDebug(common.HexToAddress("0xff"), builder.L2.Client)
	Require(t, err)
	tx, err := arbdebug.BecomeChainOwner(&ownerAuth)
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)

	// use ownerAuth to set the L1 price per unit
	Require(t, err)
	arbOwner, err := precompilesgen.NewArbOwner(common.HexToAddress("0x70"), builder.L2.Client)
	Require(t, err)
	tx, err = arbOwner.SetL1PricePerUnit(&ownerAuth, arbmath.UintToBig(initialEstimate))
	Require(t, err)
	_, err = WaitForTx(ctx, builder.L2.Client, tx.Hash(), time.Second*5)
	Require(t, err)

	arbGasInfo, err := precompilesgen.NewArbGasInfo(common.HexToAddress("0x6c"), builder.L2.Client)
	Require(t, err)
	pricerAt := func(block uint64) (*big.Int, *big.Int) {
		opts := &bind.CallOpts{Context: ctx, BlockNumber: arbmath.UintToBig(block)}
		price, err := arbGasInfo.GetL1BaseFeeEstimate(opts)
		Require(t, err)
		storedSurplus, err := arbGasInfo.GetLastL1PricingSurplus(opts)
		Require(t, err)
		return price, storedSurplus
	}
	checkedBlock, err := builder.L2.Client.BlockNumber(ctx)
	Require(t, err)
	checkedPrice, checkedSurplus := pricerAt(checkedBlock)
	lastEstimate := checkedPrice
	lastBatchCount, err := builder.L2.ConsensusNode.GetParentChainDataSource().GetBatchCount()
	Require(t, err)
	l1Header, err := builder.L1.Client.HeaderByNumber(ctx, nil)
	Require(t, err)

	rewardRecipientBalanceBefore := builder.L2.GetBalance(t, l1pricing.BatchPosterAddress)
	timesPriceAdjusted := 0

	colors.PrintBlue("Initial values")
	colors.PrintBlue("    L1 base fee ", l1Header.BaseFee)
	colors.PrintBlue("    L1 estimate ", lastEstimate)

	for i := 0; i < 256; i++ {
		tx, receipt := builder.L2.TransferBalance(t, "Owner", "Owner", common.Big1, builder.L2Info)

		// Each batch posting report is its own L2 block, which lets this loop check one pricer update at
		// a time. The pricer steers its stored surplus toward zero. It raises the price on a positive
		// surplus, or cuts it on a negative one, only to slow a surplus already shrinking toward zero.
		for ; checkedBlock < receipt.BlockNumber.Uint64(); checkedBlock++ {
			price, storedSurplus := pricerAt(checkedBlock + 1)
			priceMove := price.Cmp(checkedPrice)
			if priceMove != 0 && storedSurplus.Sign() == priceMove && storedSurplus.Cmp(checkedSurplus) != -priceMove {
				Fatal(t, "L1 price moved the wrong way for its stored surplus, which wasn't shrinking:",
					"price", checkedPrice, "->", price,
					"stored surplus", checkedSurplus, "->", storedSurplus,
					"block", checkedBlock+1)
			}
			checkedPrice, checkedSurplus = price, storedSurplus
		}

		builder.L1.TransferBalance(t, "Faucet", "Faucet", common.Big1, builder.L1Info) // generate l1 traffic

		units := compressedTxSize(t, tx) * params.TxDataNonZeroGasEIP2028
		// ArbOS converts the poster cost into gas at the price the tx pays, which
		// includes the tip once tips are collected, so the receipt's effective gas
		// price inverts that conversion.
		estimatedL1FeePerUnit := arbmath.BigDivByUint(arbmath.BigMulByUint(receipt.EffectiveGasPrice, receipt.GasUsedForL1), units)

		if !arbmath.BigEquals(lastEstimate, estimatedL1FeePerUnit) {
			l1Header, err = builder.L1.Client.HeaderByNumber(ctx, nil)
			Require(t, err)

			actualL1FeePerUnit := checkedPrice
			surplus, err := arbGasInfo.GetL1PricingSurplus(&bind.CallOpts{Context: ctx, BlockNumber: receipt.BlockNumber})
			Require(t, err)

			// Uncomment for model updates
			// colors.PrintGrey("ArbOS updated its L1 estimate")
			// colors.PrintGrey("    L1 base fee ", l1Header.BaseFee)
			// colors.PrintGrey("    L1 estimate ", lastEstimate, " ➤ ", estimatedL1FeePerUnit, " = ", actualL1FeePerUnit)
			// colors.PrintGrey("    Surplus ", surplus)
			fmt.Fprintf(
				f, "%v, %v, %v, %v, %v, %v\n", i, l1Header.BaseFee, lastEstimate,
				estimatedL1FeePerUnit, actualL1FeePerUnit, surplus,
			)

			diff := arbmath.BigAbs(arbmath.BigSub(actualL1FeePerUnit, estimatedL1FeePerUnit))
			maxDiffToAllow := arbmath.BigDivByUint(actualL1FeePerUnit, 100)
			if arbmath.BigLessThan(maxDiffToAllow, diff) { // verify that estimates is within 1% of actual
				Fatal(t, "New L1 estimate differs too much from receipt")
			}
			if arbmath.BigEquals(actualL1FeePerUnit, common.Big0) {
				Fatal(t, "Estimate is zero", i)
			}
			lastEstimate = actualL1FeePerUnit
			timesPriceAdjusted++
		}

		if i%16 == 0 {
			// Wait for the batch poster to post a new batch. Under -race
			// each poll cycle is significantly slower, so allow more retries.
			for j := 50; j > 0; j-- {
				newBatchCount, err := builder.L2.ConsensusNode.GetParentChainDataSource().GetBatchCount()
				Require(t, err)
				if newBatchCount > lastBatchCount {
					colors.PrintGrey("posted new batch ", newBatchCount)
					lastBatchCount = newBatchCount
					break
				}
				if j == 1 {
					Fatal(t, "batch count didn't update in time; stuck at", lastBatchCount, "after tx", i)
				}
				time.Sleep(time.Millisecond * 100)
			}
		}
	}

	rewardRecipientBalanceAfter := builder.L2.GetBalance(t, builder.chainConfig.ArbitrumChainParams.InitialChainOwner)
	colors.PrintMint("reward recipient balance ", rewardRecipientBalanceBefore, " ➤ ", rewardRecipientBalanceAfter)
	colors.PrintMint("price changes     ", timesPriceAdjusted)

	if timesPriceAdjusted == 0 {
		Fatal(t, "L1 gas price estimate never adjusted")
	}
	if !arbmath.BigGreaterThan(rewardRecipientBalanceAfter, rewardRecipientBalanceBefore) {
		Fatal(t, "reward recipient didn't get paid")
	}

	arbAggregator, err := precompilesgen.NewArbAggregator(common.HexToAddress("0x6d"), builder.L2.Client)
	Require(t, err)
	batchPosterAddresses, err := arbAggregator.GetBatchPosters(&bind.CallOpts{Context: ctx})
	Require(t, err)
	numReimbursed := 0
	for _, bpAddr := range batchPosterAddresses {
		if bpAddr != l1pricing.BatchPosterAddress && bpAddr != types.L1PricerFundsPoolAddress {
			numReimbursed++
			bal, err := builder.L1.Client.BalanceAt(ctx, bpAddr, nil)
			Require(t, err)
			if bal.Sign() == 0 {
				Fatal(t, "Batch poster balance is zero for", bpAddr)
			}
		}
	}
	if numReimbursed != 1 {
		Fatal(t, "Wrong number of batch posters were reimbursed", numReimbursed)
	}
}

func TestSequencerPriceAdjustsFrom1Gwei(t *testing.T) {
	testSequencerPriceAdjustsFrom(t, params.GWei)
}

func TestSequencerPriceAdjustsFrom2Gwei(t *testing.T) {
	testSequencerPriceAdjustsFrom(t, 2*params.GWei)
}

func TestSequencerPriceAdjustsFrom5Gwei(t *testing.T) {
	testSequencerPriceAdjustsFrom(t, 5*params.GWei)
}

func TestSequencerPriceAdjustsFrom10Gwei(t *testing.T) {
	testSequencerPriceAdjustsFrom(t, 10*params.GWei)
}

func TestSequencerPriceAdjustsFrom25Gwei(t *testing.T) {
	testSequencerPriceAdjustsFrom(t, 25*params.GWei)
}

func compressedTxSize(t *testing.T, tx *types.Transaction) uint64 {
	txBin, err := tx.MarshalBinary()
	Require(t, err)
	compressed, err := arbcompress.CompressLevel(txBin, 0)
	Require(t, err)
	return uint64(len(compressed))
}
