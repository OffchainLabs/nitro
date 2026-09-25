// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package smoketest

import (
	"math/big"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var restartTests = []systest.Scenario{
	systest.Test(testRunStopSequencer, systest.WithL1(), systest.WithoutExternalFollower()),
	systest.Test(testRunStopFollower, systest.WithMultiNode(), systest.WithoutExternalFollower()),
	systest.Test(testRunRestartL2Only, onDisk()...),
	systest.Test(testRunRestartSequencer, append(onDisk(), systest.WithMultiNode(), systest.WithoutExternalFollower())...),
	systest.Test(testRunRestartFollower, append(onDisk(), systest.WithMultiNode(), systest.WithoutExternalFollower())...),
	systest.Test(testRunRestartWithExecConfig, onDisk()...),
}

// onDisk keeps a node's databases on disk so a restart can reopen them. It
// also turns off geth's log index, whose reload is most of a -race restart.
func onDisk() []systest.TestOption {
	return []systest.TestOption{
		systest.WithDBEngine(systest.DBEnginePebble),
		systest.WithExecConfigOverride(func(c *gethexec.Config) { c.RPC.LogNoHistory = true }),
	}
}

func testRunStopSequencer(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))

	env.L2.Stop()
	env.L2.Stop()

	requireDataDirReleased(env, env.L2)
}

func testRunStopFollower(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	env.Follower().Stop()

	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	env.EqualBig(big.NewInt(1e12), env.L2.BalanceAt(env.L2.Info.GetAddress("User2")), "sequencer balance")

	requireDataDirReleased(env, env.Follower())
}

// requireDataDirReleased fails unless h's stack has closed, which is when it
// gives up the lock node.New takes on the data directory.
func requireDataDirReleased(env *systest.Env, h *systest.L2Handle) {
	stack, err := node.New(h.Stack.Config())
	env.Require(err, "reopen the stopped node's data directory")
	env.Require(stack.Close(), "close the reopened stack")
}

func testRunRestartL2Only(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	user2 := env.L2.Info.GetAddress("User2")
	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	head := env.L2.HeaderByNumber(nil)

	env.L2.Stop()
	stack, err := node.New(env.L2.Stack.Config())
	env.Require(err, "reopen stopped stack")
	db, err := stack.OpenDatabaseWithOptions("l2chaindata", node.DatabaseOptions{ReadOnly: true})
	env.Require(err, "open l2chaindata")
	env.Equal(head.Hash(), rawdb.ReadHeadBlockHash(db), "head block hash on disk")
	env.Require(db.Close(), "close l2chaindata")
	env.Require(stack.Close(), "close reopened stack")

	env.L2.Restart()
	env.Equal(head.Hash(), env.L2.HeaderByNumber(nil).Hash(), "head after restart")
	env.EqualBig(big.NewInt(1e12), env.L2.BalanceAt(user2), "balance after restart")

	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	env.EqualBig(big.NewInt(2e12), env.L2.BalanceAt(user2), "balance after a post-restart transfer")
}

func testRunRestartSequencer(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))

	env.L2.Restart()
	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))

	env.WaitForFollowersSync()
	env.EqualBig(big.NewInt(2e12), env.Follower().BalanceAt(env.L2.Info.GetAddress("User2")), "follower balance")
}

func testRunRestartFollower(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	env.WaitForFollowersSync()

	env.Follower().Restart()
	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))

	env.WaitForFollowersSync()
	env.EqualBig(big.NewInt(2e12), env.Follower().BalanceAt(env.L2.Info.GetAddress("User2")), "follower balance")
}

func testRunRestartWithExecConfig(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")

	env.L2.Restart(systest.RestartWithExecConfig(func(c *gethexec.Config) {
		c.RPC.RPCTxFeeCap = 1e-12
	}))

	tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	env.ErrorContains(env.L2.Client.SendTransaction(env.Ctx, tx), "exceeds the configured cap")
}
