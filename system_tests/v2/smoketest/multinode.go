// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package smoketest

import (
	"math/big"

	"github.com/offchainlabs/nitro/broadcastclient"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/wsbroadcastserver"
)

func init() {
	systest.Test(testRunMultiNodeSync, systest.WithL1(), systest.WithFollower())
	systest.Test(testRunFollowerStartsLater, systest.WithL1(), systest.WithFollower(systest.StartsLater()))
	systest.Test(testRunFollowersWithOwnConfig,
		systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
			c.Node.Feed.Output = wsbroadcastserver.DefaultTestBroadcasterConfig
			c.Node.Feed.Output.Enable = true
		}),
		systest.WithL1(), systest.WithFollower(systest.ParentChainOnly()),
		systest.WithFollower(systest.Config(func(c *systest.NodeConfig, env *systest.Env) {
			c.Node.Feed.Input = broadcastclient.DefaultTestConfig
			c.Node.Feed.Input.URL = []string{env.L2.FeedURL()}
		})))
}

func testRunMultiNodeSync(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")

	tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	env.L2.Send(tx)

	env.WaitForFollowersSync()

	bal := env.Follower().BalanceAt(env.L2.Info.GetAddress("User2"))
	env.EqualBig(big.NewInt(1e12), bal, "follower balance")
}

func testRunFollowerStartsLater(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))

	env.Follower().Start()
	env.WaitForFollowersSync()
	env.EqualBig(big.NewInt(1e12), env.Follower().BalanceAt(env.L2.Info.GetAddress("User2")), "follower balance")
}

func testRunFollowersWithOwnConfig(env *systest.Env) {
	followers := env.Followers()
	env.Len(followers, 2, "followers")
	env.True(followers[0].Consensus().BroadcastClients == nil, "the first follower reads no feed")
	env.NotNil(followers[1].Consensus().BroadcastClients, "the second follower reads the sequencer's feed")

	env.L2.Info.GenerateAccount("User2")
	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	env.WaitForFollowersSync()
	for _, f := range followers {
		env.EqualBig(big.NewInt(1e12), f.BalanceAt(env.L2.Info.GetAddress("User2")), "follower balance")
	}
}
