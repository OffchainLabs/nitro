// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package l3 holds tests that build an L3 on the L2.
package l3

import (
	"math/big"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var l3Tests = []systest.Scenario{
	systest.Test(testRunSimpleL3, systest.WithL1(), systest.WithL3(), systest.WithL3Follower()),
}

func testRunSimpleL3(env *systest.Env) {
	env.L3.Info.GenerateAccount("User2")
	user2 := env.L3.Info.GetAddress("User2")
	amount := big.NewInt(1e12)

	tx, _ := env.L3.TransferBalance("Owner", "User2", amount)
	env.EqualBig(amount, env.L3.BalanceAt(user2), "L3 sequencer balance")

	follower := env.L3Followers[0]
	follower.WaitForReceipt(tx.Hash())
	env.EqualBig(amount, follower.BalanceAt(user2), "L3 follower balance")
}
