// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package genesis

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/bold/protocol"
	nitroinit "github.com/offchainlabs/nitro/cmd/nitro/init"
	"github.com/offchainlabs/nitro/solgen/go/rollupgen"
	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var genesisAssertionTests = []systest.Scenario{
	systest.Test(testRunGenesisAssertionMigratedChainWrongRollup,
		systest.WithL1(),
		systest.WithStateScheme(systest.StateSchemeHash),
		systest.WithRollupConfigOverride(anchorGenesisAssertion)),
}

// anchoredGenesis sits past the chain's genesis block, as on a pre-BoLD chain whose
// genesis assertion BOLDUpgradeAction seeded from the legacy rollup's latestConfirmed.
var anchoredGenesis = protocol.GoGlobalState{
	BlockHash:  common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111"),
	SendRoot:   common.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222"),
	Batch:      7,
	PosInBatch: 0,
}

func anchorGenesisAssertion(cfg *rollupgen.Config) {
	anchor := protocol.ExecutionState{GlobalState: anchoredGenesis, MachineStatus: protocol.MachineStatusFinished}
	cfg.GenesisAssertionState = anchor.AsSolidityStruct()
	cfg.GenesisInboxCount = new(big.Int).SetUint64(anchoredGenesis.Batch)
}

// An anchored genesis assertion looks like a wrong rollup address by inspection alone,
// so validation is skipped only once the rollup confirms it belongs to this chain.
func testRunGenesisAssertionMigratedChainWrongRollup(env *systest.Env) {
	initDataReader := statetransfer.NewMemoryInitDataReader(&statetransfer.ArbosInitializationInfo{NextBlockNumber: 0})
	l2BlockChain := env.L2.ExecNode.Backend.ArbInterface().BlockChain()

	wrongBridge := *env.L2.Consensus.DeployInfo
	wrongBridge.Bridge = common.HexToAddress("0x000000000000000000000000000000000000dEaD")
	err := nitroinit.GetAndValidateGenesisAssertion(env.Ctx, l2BlockChain, initDataReader, &wrongBridge, env.L1.Client, true)
	env.ErrorContains(err, "reports bridge", "expected the error to name the bridge mismatch")
}
