// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"math/big"

	"github.com/ethereum/go-ethereum/arbitrum/filter"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

// withRecentWasms requires ArbOS 60 or later, the first version that keeps a
// block's recently run Stylus programs warm for its later txs.
var withRecentWasms = systest.MinArbOS(params.ArbosVersion_60)

func init() {
	systest.TestCase(testRunAddressFilterStylusCall, "ToContract", false, withReportedAddressFilter)
	systest.TestCase(testRunAddressFilterStylusCall, "ToEOA", true, withReportedAddressFilter)
	systest.Test(testRunAddressFilterStylusCacheNoLeak, systest.WithAddressFilter(), withRecentWasms)
	systest.Test(testRunStylusWarmStartCacheSurvivesRevert, withRecentWasms)
}

func testRunAddressFilterStylusCall(eoaTarget bool) systest.Scenario {
	return func(env *systest.Env) {
		endpoint := filteringReport.Get(env).endpoint
		multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
		var target common.Address
		if eoaTarget {
			target = testhelpers.RandomAddress()
		} else {
			target = env.L2.DeployWasm("Owner", systest.RustProgram("storage"))
		}
		env.L2.SetFilteredAddresses(target)

		tx := env.L2.Info.PrepareTxTo("Owner", &multicall, 10_000_000, common.Big0, systest.ArgsForMulticall(vm.CALL, target, nil, nil))
		requireReportedFilter(env, endpoint, tx, target, filter.ReasonCallTarget)
	}
}

// testRunAddressFilterStylusCacheNoLeak requires a filtered tx's Stylus call to leave
// the program cold for later txs in its block. Replay never sees the filtered tx, so
// a program it left warm would make the sequencer charge less than replay.
func testRunAddressFilterStylusCacheNoLeak(env *systest.Env) {
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	filtered := testhelpers.RandomAddress()
	env.L2.SetFilteredAddresses(filtered)

	txA := senderTx(env, "SenderA", multicall, systest.ArgsForMulticall(vm.CALL, filtered, nil, nil))
	txB := senderTx(env, "SenderB", multicall, systest.MulticallEmptyArgs())
	txC := senderTx(env, "SenderC", multicall, systest.MulticallEmptyArgs())
	block, errs := env.L2.SequenceInOneBlock(txA, txB, txC)
	requireFilteredError(env, errs[0], "a Stylus call to a filtered address")
	env.Require(errs[1], "txB")
	env.Require(errs[2], "txC")

	requireStylusInitGasDelta(env, block, txB, txC, programInitDiscount(env, multicall))
}

// testRunStylusWarmStartCacheSurvivesRevert requires a reverted tx that ran a Stylus
// program to leave it warm for later txs in its block, since the tx is still included.
func testRunStylusWarmStartCacheSurvivesRevert(env *systest.Env) {
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	arbDebugABI, err := precompilesgen.ArbDebugMetaData.GetAbi()
	env.Require(err)
	revertData, err := arbDebugABI.Pack("customRevert", uint64(32))
	env.Require(err)

	txRevert := senderTx(env, "Reverter", multicall, systest.ArgsForMulticall(vm.CALL, types.ArbDebugAddress, nil, revertData))
	txW1 := senderTx(env, "SenderW1", multicall, systest.MulticallEmptyArgs())
	txW2 := senderTx(env, "SenderW2", multicall, systest.MulticallEmptyArgs())
	block, errs := env.L2.SequenceInOneBlock(txRevert, txW1, txW2)
	for i, err := range errs {
		env.Require(err, "tx %d", i)
	}
	env.L2.Reverts(txRevert, nil)

	requireStylusInitGasDelta(env, block, txW1, txW2, 0)
}

// senderTx funds a new account named sender and signs its call to target.
func senderTx(env *systest.Env, sender string, target common.Address, data []byte) *types.Transaction {
	env.L2.Info.GenerateAccount(sender)
	env.L2.TransferBalance("Owner", sender, big.NewInt(1e18))
	return env.L2.Info.PrepareTxTo(sender, &target, 10_000_000, nil, data)
}

// programInitDiscount is how much less gas program's init takes when it's already warm.
func programInitDiscount(env *systest.Env, program common.Address) uint64 {
	arbWasm := systest.Bind(env.L2, precompilesgen.NewArbWasm, types.ArbWasmAddress)
	initGas, err := arbWasm.ProgramInitGas(env.L2.CallOpts(), program)
	env.Require(err)
	env.True(initGas.Gas > initGas.GasWhenCached, "a warm init should take less gas than a cold one")
	return initGas.Gas - initGas.GasWhenCached
}

// requireStylusInitGasDelta requires first and second, identical Stylus calls from
// different senders, to succeed in block and to differ in L2 gas by delta.
func requireStylusInitGasDelta(env *systest.Env, block *types.Block, first, second *types.Transaction, delta uint64) {
	env.NotNil(block, "no block was sequenced")
	var l2Gas [2]uint64
	for i, tx := range []*types.Transaction{first, second} {
		receipt := env.L2.Succeeds(tx, nil)
		env.Equal(block.NumberU64(), receipt.BlockNumber.Uint64(), "tx %d's block", i)
		// The poster's L1 charge depends on the block's contents, not on the call.
		l2Gas[i] = receipt.GasUsed - receipt.GasUsedForL1
	}
	env.Equal(delta, l2Gas[0]-l2Gas[1], "L2 gas of the first call (%d) less the second (%d)", l2Gas[0], l2Gas[1])
}
