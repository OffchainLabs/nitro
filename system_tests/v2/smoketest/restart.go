// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package smoketest

import (
	"math/big"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var restartTests = []systest.Scenario{
	systest.Test(testRunStopSequencer, systest.WithL1()),
	systest.Test(testRunStopFollower, systest.WithMultiNode()),
}

func testRunStopSequencer(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))

	env.L2.Stop()
	env.L2.Stop()

	_, err := env.L2.Client.BlockNumber(env.Ctx)
	env.True(err != nil, "sequencer client still answers after Stop")
}

func testRunStopFollower(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	env.Follower().Stop()

	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	env.EqualBig(big.NewInt(1e12), env.L2.BalanceAt(env.L2.Info.GetAddress("User2")), "sequencer balance")

	_, err := env.Follower().Client.BlockNumber(env.Ctx)
	env.True(err != nil, "follower client still answers after Stop")
}
