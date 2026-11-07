// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package genesis

import (
	"log/slog"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/offchainlabs/nitro/bold/protocol"
	nitroinit "github.com/offchainlabs/nitro/cmd/nitro/init"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func init() {
	systest.Test(testRunGenesisAssertionMigratedChain,
		systest.WithL1(),
		systest.WithRollupConfigOverride(anchorGenesisAssertion),
		systest.WithLogCapture(slog.LevelInfo))
	systest.Test(testRunGenesisAssertionMigratedChainWrongRollup,
		systest.WithL1(),
		systest.WithRollupConfigOverride(anchorGenesisAssertion))
	systest.Test(testRunGenesisAssertionMigratedChainOnArbitrumParent,
		systest.WithL1(), systest.WithL3(),
		systest.WithL3RollupConfigOverride(anchorGenesisAssertion),
		systest.WithLogCapture(slog.LevelInfo))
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
	l2BlockChain := env.L2.Internals().Exec.Backend.ArbInterface().BlockChain()

	wrongBridge := *env.L2.Config().Rollup
	wrongBridge.Bridge = common.HexToAddress("0x000000000000000000000000000000000000dEaD")
	err := nitroinit.GetAndValidateGenesisAssertion(env.Ctx, l2BlockChain, initDataReader, &wrongBridge, env.L1.Client, true)
	env.ErrorContains(err, "reports bridge", "expected the error to name the bridge mismatch")
}

func testRunGenesisAssertionMigratedChain(env *systest.Env) {
	validateAnchoredGenesis(env, env.L2, env.L1.Client)
}

// Validation passes on an Arbitrum parent too, where the genesis assertion's creation event
// can't be found from `rollupDeploymentBlock`, which is an L1 block number.
func testRunGenesisAssertionMigratedChainOnArbitrumParent(env *systest.Env) {
	validateAnchoredGenesis(env, env.L3, env.L2.Client)
}

func validateAnchoredGenesis(env *systest.Env, chain *systest.L2Handle, parent *ethclient.Client) {
	initDataReader := statetransfer.NewMemoryInitDataReader(&statetransfer.ArbosInitializationInfo{NextBlockNumber: 0})
	blockChain := chain.Internals().Exec.Backend.ArbInterface().BlockChain()
	env.Require(nitroinit.GetAndValidateGenesisAssertion(env.Ctx, blockChain, initDataReader, chain.Config().Rollup, parent, true))
	env.WaitForLog("Genesis assertion is anchored past the local genesis block")
}
