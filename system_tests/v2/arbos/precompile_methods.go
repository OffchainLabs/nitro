// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/l1pricing"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var emptyKeccakAddress = common.BytesToAddress(crypto.Keccak256([]byte{})[:20])

// Each MinArbOS is the earliest ArbOS version that has every method its scenario calls.
var precompileMethodTests = []systest.Scenario{
	systest.Test(testRunL1BaseFeeEstimateInertia),
	systest.Test(testRunL1PricingInertia),
	systest.Test(testRunL1PricingRewardRate, systest.MinArbOS(params.ArbosVersion_11)),
	systest.Test(testRunL1PricingRewardRecipient, systest.MinArbOS(params.ArbosVersion_11)),
	systest.Test(testRunL2GasPricingInertia),
	systest.Test(testRunL2GasBacklogTolerance),
	systest.Test(testRunPerBatchGasCharge),
	systest.Test(testRunL1PricingEquilibrationUnits, systest.MinArbOS(params.ArbosVersion_20)),
	systest.Test(testRunGasAccountingParams, systest.MinArbOS(params.ArbosVersion_50)),
	systest.Test(testRunCurrentTxL1GasFees),
	systest.Test(testRunArbOwnerMaxTxAndBlockGasLimit, systest.WithArbOS(params.ArbosVersion_50)),
	systest.Test(testRunGetBrotliCompressionLevel, systest.MinArbOS(params.ArbosVersion_20)),
	systest.Test(testRunArbStatistics),
	systest.Test(testRunArbosFeatures, systest.MinArbOS(params.ArbosVersion_40)),
	systest.Test(testRunArbFunctionTable),
	systest.Test(testRunArbAggregatorBaseFee),
	systest.Test(testRunFeeAccounts, systest.MinArbOS(params.ArbosVersion_5)),
	systest.Test(testRunChainOwners, systest.MinArbOS(params.ArbosVersion_11)),
	systest.Test(testRunArbAggregatorBatchPosters),
	systest.Test(testRunArbAggregatorGetPreferredAggregator),
	systest.Test(testRunArbDebugOverwriteContractCode),
}

func bindArbOwnerAndArbGasInfo(env *systest.Env) (*precompilesgen.ArbOwner, *precompilesgen.ArbGasInfo) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	arbGasInfo, err := precompilesgen.NewArbGasInfo(types.ArbGasInfoAddress, env.L2.Client)
	env.Require(err)
	return arbOwner, arbGasInfo
}

func testRunL1BaseFeeEstimateInertia(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbOwner, arbGasInfo := bindArbOwnerAndArbGasInfo(env)

	inertia := uint64(11)
	tx, err := arbOwner.SetL1BaseFeeEstimateInertia(&auth, inertia)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	arbGasInfoInertia, err := arbGasInfo.GetL1BaseFeeEstimateInertia(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.Equal(inertia, arbGasInfoInertia, "unexpected inertia")
}

func testRunL1PricingInertia(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbOwner, arbGasInfo := bindArbOwnerAndArbGasInfo(env)

	inertia := uint64(12)
	tx, err := arbOwner.SetL1PricingInertia(&auth, inertia)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	// GetL1BaseFeeEstimateInertia reads the value SetL1PricingInertia writes.
	arbGasInfoInertia, err := arbGasInfo.GetL1BaseFeeEstimateInertia(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.Equal(inertia, arbGasInfoInertia, "unexpected inertia")
}

func testRunL1PricingRewardRate(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbOwner, arbGasInfo := bindArbOwnerAndArbGasInfo(env)

	perUnitReward := uint64(13)
	tx, err := arbOwner.SetL1PricingRewardRate(&auth, perUnitReward)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	arbGasInfoPerUnitReward, err := arbGasInfo.GetL1RewardRate(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.Equal(perUnitReward, arbGasInfoPerUnitReward, "unexpected per unit reward")
}

func testRunL1PricingRewardRecipient(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbOwner, arbGasInfo := bindArbOwnerAndArbGasInfo(env)

	tx, err := arbOwner.SetL1PricingRewardRecipient(&auth, emptyKeccakAddress)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	arbGasInfoRewardRecipient, err := arbGasInfo.GetL1RewardRecipient(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.Equal(emptyKeccakAddress, arbGasInfoRewardRecipient, "unexpected reward recipient")
}

func testRunL2GasPricingInertia(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbOwner, arbGasInfo := bindArbOwnerAndArbGasInfo(env)

	inertia := uint64(14)
	tx, err := arbOwner.SetL2GasPricingInertia(&auth, inertia)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	arbGasInfoInertia, err := arbGasInfo.GetPricingInertia(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.Equal(inertia, arbGasInfoInertia, "unexpected inertia")
}

func testRunL2GasBacklogTolerance(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbOwner, arbGasInfo := bindArbOwnerAndArbGasInfo(env)

	gasTolerance := uint64(15)
	tx, err := arbOwner.SetL2GasBacklogTolerance(&auth, gasTolerance)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	arbGasInfoGasTolerance, err := arbGasInfo.GetGasBacklogTolerance(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.Equal(gasTolerance, arbGasInfoGasTolerance, "unexpected gas tolerance")
}

func testRunPerBatchGasCharge(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbOwner, arbGasInfo := bindArbOwnerAndArbGasInfo(env)

	perBatchGasCharge := int64(16)
	tx, err := arbOwner.SetPerBatchGasCharge(&auth, perBatchGasCharge)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	arbGasInfoPerBatchGasCharge, err := arbGasInfo.GetPerBatchGasCharge(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.Equal(perBatchGasCharge, arbGasInfoPerBatchGasCharge, "unexpected per batch gas charge")
}

func testRunL1PricingEquilibrationUnits(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbOwner, arbGasInfo := bindArbOwnerAndArbGasInfo(env)

	equilUnits := big.NewInt(17)
	tx, err := arbOwner.SetL1PricingEquilibrationUnits(&auth, equilUnits)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	arbGasInfoEquilUnits, err := arbGasInfo.GetL1PricingEquilibrationUnits(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.EqualBig(equilUnits, arbGasInfoEquilUnits, "unexpected equilibration units")
}

func testRunGasAccountingParams(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbOwner, arbGasInfo := bindArbOwnerAndArbGasInfo(env)

	speedLimit := uint64(18)
	blockGasLimit := uint64(19)
	tx, err := arbOwner.SetSpeedLimit(&auth, speedLimit)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	tx, err = arbOwner.SetMaxBlockGasLimit(&auth, blockGasLimit)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	arbGasInfoSpeedLimit, arbGasInfoPoolSize, arbGasInfoBlockGasLimit, err := arbGasInfo.GetGasAccountingParams(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.EqualBig(new(big.Int).SetUint64(speedLimit), arbGasInfoSpeedLimit, "unexpected speed limit")
	env.EqualBig(new(big.Int).SetUint64(blockGasLimit), arbGasInfoPoolSize, "unexpected pool size")
	env.EqualBig(new(big.Int).SetUint64(blockGasLimit), arbGasInfoBlockGasLimit, "unexpected block gas limit")
}

func testRunCurrentTxL1GasFees(env *systest.Env) {
	arbGasInfo, err := precompilesgen.NewArbGasInfo(types.ArbGasInfoAddress, env.L2.Client)
	env.Require(err)

	currTxL1GasFees, err := arbGasInfo.GetCurrentTxL1GasFees(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.NotNil(currTxL1GasFees, "currTxL1GasFees is nil")
	env.True(currTxL1GasFees.Sign() > 0, "expected currTxL1GasFees to be greater than 0, got %v", currTxL1GasFees)
}

func testRunArbOwnerMaxTxAndBlockGasLimit(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbOwner, arbGasInfo := bindArbOwnerAndArbGasInfo(env)
	callOpts := &bind.CallOpts{Context: env.Ctx}

	wantTxGasLimit := uint64(3000000)
	wantBlockGasLimit := uint64(4000000)
	tx, err := arbOwner.SetMaxTxGasLimit(&auth, wantTxGasLimit)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	tx, err = arbOwner.SetMaxBlockGasLimit(&auth, wantBlockGasLimit)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	statedb, err := env.L2.ExecNode.Backend.ArbInterface().BlockChain().State()
	env.Require(err)
	arbosSt, err := arbosState.OpenArbosState(statedb, burn.NewSystemBurner(nil, false))
	env.Require(err)

	haveTxGasLimit, err := arbosSt.L2PricingState().PerTxGasLimit()
	env.Require(err)
	env.Equal(wantTxGasLimit, haveTxGasLimit, "txGasLimit mismatch")
	haveBlockGasLimit, err := arbosSt.L2PricingState().PerBlockGasLimit()
	env.Require(err)
	env.Equal(wantBlockGasLimit, haveBlockGasLimit, "blockGasLimit mismatch")

	haveTxGasLimitArbGasInfo, err := arbGasInfo.GetMaxTxGasLimit(callOpts)
	env.Require(err)
	env.EqualBig(new(big.Int).SetUint64(wantTxGasLimit), haveTxGasLimitArbGasInfo, "arbGasInfo txGasLimit mismatch")
	_, _, arbGasInfoBlockGasLimit, err := arbGasInfo.GetGasAccountingParams(callOpts)
	env.Require(err)
	env.EqualBig(new(big.Int).SetUint64(wantBlockGasLimit), arbGasInfoBlockGasLimit, "arbGasInfo blockGasLimit mismatch")
}

func testRunGetBrotliCompressionLevel(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")

	arbOwnerPublic, err := precompilesgen.NewArbOwnerPublic(types.ArbOwnerPublicAddress, env.L2.Client)
	env.Require(err)
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)

	brotliCompressionLevel := uint64(11)
	tx, err := arbOwner.SetBrotliCompressionLevel(&auth, brotliCompressionLevel)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	retrievedBrotliCompressionLevel, err := arbOwnerPublic.GetBrotliCompressionLevel(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.Equal(brotliCompressionLevel, retrievedBrotliCompressionLevel, "unexpected brotli compression level")
}

func testRunArbStatistics(env *systest.Env) {
	arbStatistics, err := precompilesgen.NewArbStatistics(types.ArbStatisticsAddress, env.L2.Client)
	env.Require(err)

	blockNum, _, _, _, _, _, err := arbStatistics.GetStats(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)

	expectedBlockNum, err := env.L2.Client.BlockNumber(env.Ctx)
	env.Require(err)
	env.Equal(expectedBlockNum, blockNum.Uint64(), "unexpected block number")
}

func testRunArbosFeatures(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbOwnerPublic, err := precompilesgen.NewArbOwnerPublic(types.ArbOwnerPublicAddress, env.L2.Client)
	env.Require(err)
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)

	isCDPIEnabled, err := arbOwnerPublic.IsCalldataPriceIncreaseEnabled(callOpts)
	env.Require(err)
	env.True(!isCDPIEnabled, "expected calldata price increase to be disabled")

	tx, err := arbOwner.SetCalldataPriceIncrease(&auth, true)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	isCDPIEnabled, err = arbOwnerPublic.IsCalldataPriceIncreaseEnabled(callOpts)
	env.Require(err)
	env.True(isCDPIEnabled, "expected calldata price increase to be enabled")
}

func testRunArbFunctionTable(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbFunctionTable, err := precompilesgen.NewArbFunctionTable(types.ArbFunctionTableAddress, env.L2.Client)
	env.Require(err)

	// Upload is a no-op, so the table stays empty.
	tx, err := arbFunctionTable.Upload(&auth, []byte{0, 0, 0, 0})
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	size, err := arbFunctionTable.Size(callOpts, emptyKeccakAddress)
	env.Require(err)
	env.EqualBig(big.NewInt(0), size, "unexpected function table size")

	_, _, _, err = arbFunctionTable.Get(callOpts, emptyKeccakAddress, big.NewInt(10))
	env.NotNil(err, "expected Get to fail")
}

func testRunArbAggregatorBaseFee(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")

	arbAggregator, err := precompilesgen.NewArbAggregator(types.ArbAggregatorAddress, env.L2.Client)
	env.Require(err)

	tx, err := arbAggregator.SetTxBaseFee(&auth, common.Address{}, big.NewInt(1))
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	fee, err := arbAggregator.GetTxBaseFee(&bind.CallOpts{Context: env.Ctx}, common.Address{})
	env.Require(err)
	env.EqualBig(big.NewInt(0), fee, "unexpected tx base fee")
}

func testRunFeeAccounts(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)

	env.L2.Info.GenerateAccount("User2")
	addr := env.L2.Info.GetAddress("User2")

	tx, err := arbOwner.SetNetworkFeeAccount(&auth, addr)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	feeAccount, err := arbOwner.GetNetworkFeeAccount(callOpts)
	env.Require(err)
	env.Equal(addr, feeAccount, "unexpected network fee account")

	tx, err = arbOwner.SetInfraFeeAccount(&auth, addr)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	feeAccount, err = arbOwner.GetInfraFeeAccount(callOpts)
	env.Require(err)
	env.Equal(addr, feeAccount, "unexpected infra fee account")
}

func testRunChainOwners(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbOwnerPublic, err := precompilesgen.NewArbOwnerPublic(types.ArbOwnerPublicAddress, env.L2.Client)
	env.Require(err)
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)

	env.L2.Info.GenerateAccount("Owner2")
	chainOwnerAddr2 := env.L2.Info.GetAddress("Owner2")
	tx, err := arbOwner.AddChainOwner(&auth, chainOwnerAddr2)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	isChainOwner, err := arbOwnerPublic.IsChainOwner(callOpts, chainOwnerAddr2)
	env.Require(err)
	env.True(isChainOwner, "expected owner2 to be a chain owner")

	chainOwnersArbOwnerPublic, err := arbOwnerPublic.GetAllChainOwners(callOpts)
	env.Require(err)
	chainOwnersArbOwner, err := arbOwner.GetAllChainOwners(callOpts)
	env.Require(err)
	env.Equal(chainOwnersArbOwnerPublic, chainOwnersArbOwner, "expected chain owners to be the same")
	env.True(slices.Contains(chainOwnersArbOwner, env.L2.Info.GetAddress("Owner")), "expected owner to be in chain owners")

	tx, err = arbOwner.RemoveChainOwner(&auth, chainOwnerAddr2)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	isChainOwner, err = arbOwnerPublic.IsChainOwner(callOpts, chainOwnerAddr2)
	env.Require(err)
	env.True(!isChainOwner, "expected owner2 to not be a chain owner")

	_, err = arbOwnerPublic.RectifyChainOwner(&auth, env.L2.Info.GetAddress("Owner"))
	env.NotNil(err, "expected rectify chain owner to revert since it is already an owner")
	env.Equal("execution reverted", err.Error(), "unexpected RectifyChainOwner error")
}

func testRunArbAggregatorBatchPosters(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbAggregator, err := precompilesgen.NewArbAggregator(types.ArbAggregatorAddress, env.L2.Client)
	env.Require(err)

	bps, err := arbAggregator.GetBatchPosters(callOpts)
	env.Require(err)
	env.Len(bps, 1, "expected one batch poster")

	tx, err := arbAggregator.AddBatchPoster(&auth, emptyKeccakAddress)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	bps, err = arbAggregator.GetBatchPosters(callOpts)
	env.Require(err)
	env.Len(bps, 2, "expected two batch posters")
	env.True(slices.Contains(bps, emptyKeccakAddress), "expected addr to be a batch poster")
}

func testRunArbAggregatorGetPreferredAggregator(env *systest.Env) {
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbAggregator, err := precompilesgen.NewArbAggregator(types.ArbAggregatorAddress, env.L2.Client)
	env.Require(err)

	prefAgg, isDefault, err := arbAggregator.GetPreferredAggregator(callOpts, emptyKeccakAddress)
	env.Require(err)
	env.True(isDefault, "expected default preferred aggregator")
	env.Equal(l1pricing.BatchPosterAddress, prefAgg, "unexpected preferred aggregator")

	prefAgg, err = arbAggregator.GetDefaultAggregator(callOpts)
	env.Require(err)
	env.Equal(l1pricing.BatchPosterAddress, prefAgg, "unexpected default aggregator")
}

func testRunArbDebugOverwriteContractCode(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbDebug, err := precompilesgen.NewArbDebug(types.ArbDebugAddress, env.L2.Client)
	env.Require(err)

	env.Len(env.L2.CodeAt(emptyKeccakAddress, nil), 0, "expected code to be empty")

	testCodeA := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	tx, err := arbDebug.OverwriteContractCode(&auth, emptyKeccakAddress, testCodeA)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	env.Equal(testCodeA, env.L2.CodeAt(emptyKeccakAddress, nil), "unexpected code A")

	testCodeB := []byte{9, 8, 7, 6, 5, 4, 3, 2, 1, 0}
	tx, err = arbDebug.OverwriteContractCode(&auth, emptyKeccakAddress, testCodeB)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	env.Equal(testCodeB, env.L2.CodeAt(emptyKeccakAddress, nil), "unexpected code B")
}
