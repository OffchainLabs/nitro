// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"math/big"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var executionClientOnlyTests = []systest.Scenario{
	systest.Test(testRunExecutionClientOnly, systest.WithMultiNode(systest.FollowerExecutionClientOnly())),
}

func testRunExecutionClientOnly(env *systest.Env) {
	env.True(env.Follower().Consensus.ExecutionRecorder == nil, "replica consensus has an execution recorder")
	env.L2.Info.GenerateAccount("User2")
	for range 3 {
		tx, _ := env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
		env.WaitForFollowersSync()
		env.Follower().EnsureTxSucceeded(tx)
	}
	env.EqualBig(big.NewInt(3e12), env.Follower().BalanceAt(env.L2.Info.GetAddress("User2")), "replica balance")
}
