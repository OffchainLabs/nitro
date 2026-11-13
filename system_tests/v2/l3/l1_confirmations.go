// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package l3

import (
	"log/slog"
	"regexp"
	"slices"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func init() {
	systest.Test(testRunGetL1ConfirmationsForL3,
		systest.WithL1(), systest.WithL3(), systest.WithLogCapture(slog.LevelDebug))
	systest.Test(testRunGetL1ConfirmationsForL3WithL2WithoutConsensusArbRPC,
		systest.WithL1(), systest.WithSequencer(systest.Config(withoutArbRPC)),
		systest.WithL3(), systest.WithLogCapture(slog.LevelDebug))
}

// The scenarios mine this many L1 blocks after the L3's genesis reaches L1, so the genesis
// should report at least this many L1 confirmations.
const l1Blocks = 100

var arbRPCFallback = regexp.QuoteMeta(arbnode.FailedToUseArbGetL1ConfirmationsRPCFromParentChainLogMsg)

func testRunGetL1ConfirmationsForL3(env *systest.Env) {
	checkL1ConfirmationsOfL3Genesis(env)
	env.RequireNotLogged(arbRPCFallback)
}

func testRunGetL1ConfirmationsForL3WithL2WithoutConsensusArbRPC(env *systest.Env) {
	checkL1ConfirmationsOfL3Genesis(env)
	env.WaitForLog(arbRPCFallback)
}

func withoutArbRPC(c *systest.NodeConfig, _ *systest.Env) {
	c.Stack.HTTPModules = slices.DeleteFunc(slices.Clone(c.Stack.HTTPModules), func(m string) bool { return m == "arb" })
}

func checkL1ConfirmationsOfL3Genesis(env *systest.Env) {
	env.L3.WaitForBatchCount(1)
	// The L3's genesis has L1 confirmations only once an L2 batch holds the L2 block that holds the
	// L3's genesis batch. A batch holding a later transfer holds that block too.
	_, receipt := env.L2.TransferBalance("User", "User", common.Big0)
	env.L2.WaitForBatchContaining(arbutil.MessageIndex(receipt.BlockNumber.Uint64()))
	env.L2.WaitForParentHead(env.L1.BlockNumber())
	genesis, err := env.L3.Client.BlockByNumber(env.Ctx, common.Big0)
	env.Require(err)

	fromNodeInterface, fromRPC := env.L3.L1Confirmations(genesis)
	env.True(fromNodeInterface < l1Blocks && fromRPC < l1Blocks,
		"L1 confirmations before mining: %d from NodeInterface, %d from arb_getL1Confirmations", fromNodeInterface, fromRPC)

	env.L1.AdvanceBlocks(l1Blocks)
	env.L2.WaitForParentHead(env.L1.BlockNumber())

	fromNodeInterface, fromRPC = env.L3.L1Confirmations(genesis)
	env.True(fromNodeInterface >= l1Blocks && fromRPC >= l1Blocks,
		"L1 confirmations after mining %d L1 blocks: %d from NodeInterface, %d from arb_getL1Confirmations", l1Blocks, fromNodeInterface, fromRPC)
}
