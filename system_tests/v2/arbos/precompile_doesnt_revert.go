// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"encoding/json"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/l1pricing"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// DoesntRevert tests are useful to check if precompile calls revert due to differences in the
// return types of a contract between go and solidity.
// They are not a substitute for unit tests, as they don't test the actual functionality of the precompile.
var precompileDoesntRevertTests = []systest.Scenario{
	systest.Test(testRunArbAddressTableDoesntRevert),
	systest.Test(testRunArbAggregatorDoesntRevert),
	systest.Test(testRunArbosTestDoesntRevert),
	systest.Test(testRunArbSysDoesntRevert),
	// Both pins below are the highest ArbOS gate among the methods their scenario calls.
	systest.Test(testRunArbOwnerDoesntRevert, systest.MinArbOS(params.ArbosVersion_11)),
	systest.Test(testRunArbGasInfoDoesntRevert, systest.MinArbOS(params.ArbosVersion_20)),
	systest.Test(testRunArbRetryableTxDoesntRevert),
}

func testRunArbAddressTableDoesntRevert(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbAddressTable, err := precompilesgen.NewArbAddressTable(types.ArbAddressTableAddress, env.L2.Client)
	env.Require(err)

	addr := common.BytesToAddress(crypto.Keccak256([]byte{})[:20])

	exists, err := arbAddressTable.AddressExists(callOpts, addr)
	env.Require(err)
	env.True(!exists, "expected address to not exist")

	tx, err := arbAddressTable.Register(&auth, addr)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	idx, err := arbAddressTable.Lookup(callOpts, addr)
	env.Require(err)

	retrievedAddr, err := arbAddressTable.LookupIndex(callOpts, idx)
	env.Require(err)
	env.Equal(addr, retrievedAddr, "unexpected retrieved address")

	size, err := arbAddressTable.Size(callOpts)
	env.Require(err)
	env.EqualBig(big.NewInt(1), size, "unexpected address table size")

	tx, err = arbAddressTable.Compress(&auth, addr)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	res := []uint8{128}
	_, _, err = arbAddressTable.Decompress(callOpts, res, big.NewInt(0))
	env.Require(err)
}

func testRunArbAggregatorDoesntRevert(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbAggregator, err := precompilesgen.NewArbAggregator(types.ArbAggregatorAddress, env.L2.Client)
	env.Require(err)

	tx, err := arbAggregator.SetFeeCollector(&auth, l1pricing.BatchPosterAddress, common.Address{})
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	_, err = arbAggregator.GetFeeCollector(callOpts, l1pricing.BatchPosterAddress)
	env.Require(err)
}

func testRunArbosTestDoesntRevert(env *systest.Env) {
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbosTest, err := precompilesgen.NewArbosTest(types.ArbosTestAddress, env.L2.Client)
	env.Require(err)

	err = arbosTest.BurnArbGas(callOpts, big.NewInt(1))
	env.Require(err)
}

func testRunArbSysDoesntRevert(env *systest.Env) {
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, env.L2.Client)
	env.Require(err)

	addr1 := common.BytesToAddress(crypto.Keccak256([]byte{})[:20])
	addr2 := common.BytesToAddress(crypto.Keccak256([]byte{})[:20])
	_, err = arbSys.MapL1SenderContractAddressToL2Alias(callOpts, addr1, addr2)
	env.Require(err)
}

func testRunArbOwnerDoesntRevert(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)

	chainConfig := chaininfo.ArbitrumDevTestChainConfig()
	chainConfig.ArbitrumChainParams.MaxCodeSize = 100
	serializedChainConfig, err := json.Marshal(chainConfig)
	env.Require(err)
	tx, err := arbOwner.SetChainConfig(&auth, string(serializedChainConfig))
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	tx, err = arbOwner.SetAmortizedCostCapBips(&auth, 77734)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	tx, err = arbOwner.ReleaseL1PricerSurplusFunds(&auth, big.NewInt(1))
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	tx, err = arbOwner.SetL2BaseFee(&auth, big.NewInt(1))
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
}

func testRunArbGasInfoDoesntRevert(env *systest.Env) {
	callOpts := &bind.CallOpts{Context: env.Ctx}
	addr := common.BytesToAddress(crypto.Keccak256([]byte{})[:20])

	arbGasInfo, err := precompilesgen.NewArbGasInfo(types.ArbGasInfoAddress, env.L2.Client)
	env.Require(err)

	_, err = arbGasInfo.GetGasBacklog(callOpts)
	env.Require(err)

	_, err = arbGasInfo.GetLastL1PricingUpdateTime(callOpts)
	env.Require(err)

	_, err = arbGasInfo.GetL1PricingFundsDueForRewards(callOpts)
	env.Require(err)

	_, err = arbGasInfo.GetL1PricingUnitsSinceUpdate(callOpts)
	env.Require(err)

	_, err = arbGasInfo.GetLastL1PricingSurplus(callOpts)
	env.Require(err)

	_, _, _, err = arbGasInfo.GetPricesInArbGas(callOpts)
	env.Require(err)

	_, _, _, err = arbGasInfo.GetPricesInArbGasWithAggregator(callOpts, addr)
	env.Require(err)

	_, err = arbGasInfo.GetAmortizedCostCapBips(callOpts)
	env.Require(err)

	_, err = arbGasInfo.GetL1FeesAvailable(callOpts)
	env.Require(err)

	_, _, _, _, _, _, err = arbGasInfo.GetPricesInWeiWithAggregator(callOpts, addr)
	env.Require(err)
}

func testRunArbRetryableTxDoesntRevert(env *systest.Env) {
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbRetryableTx, err := precompilesgen.NewArbRetryableTx(types.ArbRetryableTxAddress, env.L2.Client)
	env.Require(err)

	_, err = arbRetryableTx.GetCurrentRedeemer(callOpts)
	env.Require(err)
}
