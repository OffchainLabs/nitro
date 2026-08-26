// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package genesis holds tests covering chain genesis and initial state.
package genesis

import (
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

// Named rather than derived: scenario names share one flat namespace across
// every package in the aggregate runner, and -systest.tests globs against it.
var contractStateTests = []systest.Scenario{
	systest.Test(testRunContractState,
		systest.Named("GenesisContractState"),
		systest.WithInitDataOverride(seedGenesisContracts)),
}

// Each contract gets a set of storage cells with values, and code that returns a sum of their cell
// Getting expectedsum proves both code and storage cells are correct
func InitOneContract(prand *testhelpers.PseudoRandomDataSource) (*statetransfer.AccountInitContractInfo, *big.Int) {
	storageMap := make(map[common.Hash]common.Hash)
	code := []byte{0x60, 0x0} // PUSH1 0
	sum := big.NewInt(0)
	// #nosec G115
	numCells := int(prand.GetUint64() % 1000)
	for i := 0; i < numCells; i++ {
		storageAddr := prand.GetHash()
		storageVal := common.BytesToHash(prand.GetAddress().Bytes()) // 20 bytes so sum won't overflow
		code = append(code, 0x7f)                                    // PUSH32
		code = append(code, storageAddr[:]...)                       // storageAdr
		code = append(code, 0x54)                                    // SLOAD
		code = append(code, 0x01)                                    // ADD
		storageMap[storageAddr] = storageVal
		sum.Add(sum, storageVal.Big())
	}
	code = append(code, 0x60, 0x00) // PUSH1 0
	code = append(code, 0x52)       // MSTORE
	code = append(code, 0x60, 0x20) // PUSH1 32
	code = append(code, 0x60, 0x00) // PUSH1 0
	code = append(code, 0xf3)       // RETURN
	return &statetransfer.AccountInitContractInfo{
		ContractStorage: storageMap,
		Code:            code,
	}, sum
}

// expectedSums and genesisAccounts are read concurrently by every matrix cell's
// override, so neither may be mutated after this assignment.
var expectedSums, genesisAccounts = initContracts()

func initContracts() (map[common.Address]*big.Int, []statetransfer.AccountInitializationInfo) {
	expectedSums := make(map[common.Address]*big.Int)
	var accounts []statetransfer.AccountInitializationInfo
	// The *testing.T is ignored, and package init has none to give.
	prand := testhelpers.NewPseudoRandomDataSource(nil, 1)
	for i := 0; i < 50; i++ {
		contractData, sum := InitOneContract(prand)
		accountAddress := prand.GetAddress()
		accountInfo := statetransfer.AccountInitializationInfo{
			Addr:         accountAddress,
			EthBalance:   big.NewInt(0),
			Nonce:        1,
			ContractInfo: contractData,
		}
		accounts = append(accounts, accountInfo)
		expectedSums[accountAddress] = sum
	}
	return expectedSums, accounts
}

func seedGenesisContracts(initData *statetransfer.ArbosInitializationInfo) {
	initData.Accounts = append(initData.Accounts, genesisAccounts...)
}

func testRunContractState(env *systest.Env) {
	for accountAddress, sum := range expectedSums {
		msg := ethereum.CallMsg{
			To: &accountAddress,
		}
		res := env.L2.CallContract(msg, big.NewInt(0))
		resBig := new(big.Int).SetBytes(res)
		env.EqualBig(sum, resBig, "wrong sum for address %v", accountAddress)
	}
}
