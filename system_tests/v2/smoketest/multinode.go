// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package smoketest

import (
	"fmt"
	"math/big"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/broadcastclient"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/wsbroadcastserver"
)

var multiNodeTests = []systest.Scenario{
	systest.Test(testRunMultiNodeSync, systest.WithMultiNode()),
	systest.Test(testRunFollowersWithOwnConfig,
		systest.WithNodeConfigOverride(func(c *arbnode.Config) {
			c.Feed.Output = wsbroadcastserver.DefaultTestBroadcasterConfig
			c.Feed.Output.Enable = true
		}),
		systest.WithMultiNode(),
		systest.WithMultiNode(systest.FollowerNodeConfig(func(c *arbnode.Config, env *systest.Env) {
			c.Feed.Input = broadcastclient.DefaultTestConfig
			c.Feed.Input.URL = []string{fmt.Sprintf("ws://%s/feed", env.L2.Consensus.BroadcastServer.ListenerAddr())}
		}))),
}

func testRunMultiNodeSync(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")

	tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	env.L2.SendTx(tx)
	env.L2.EnsureTxSucceeded(tx)

	env.WaitForFollowersSync()

	bal := env.Follower().BalanceAt(env.L2.Info.GetAddress("User2"))
	env.EqualBig(big.NewInt(1e12), bal, "follower balance")
}

func testRunFollowersWithOwnConfig(env *systest.Env) {
	followers := env.Followers()
	env.Len(followers, 2, "followers")
	env.True(followers[0].Consensus.BroadcastClients == nil, "the first follower reads no feed")
	env.NotNil(followers[1].Consensus.BroadcastClients, "the second follower reads the sequencer's feed")

	env.L2.Info.GenerateAccount("User2")
	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	env.WaitForFollowersSync()
	for _, f := range followers {
		env.EqualBig(big.NewInt(1e12), f.BalanceAt(env.L2.Info.GetAddress("User2")), "follower balance")
	}
}
