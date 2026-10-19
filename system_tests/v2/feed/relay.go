// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package feed holds the sequencer feed tests: followers and relays that read it.
package feed

import (
	"fmt"
	"math/big"

	"github.com/offchainlabs/nitro/broadcastclient"
	"github.com/offchainlabs/nitro/relay"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/wsbroadcastserver"
)

var relayTests = []systest.Scenario{
	systest.Test(testRunRelayedSequencerFeed, systest.WithFollower(systest.Config(readThroughRelay))),
}

// readThroughRelay starts a relay on the sequencer's feed and points the
// follower at the relay instead of the sequencer.
func readThroughRelay(c *systest.NodeConfig, env *systest.Env) {
	config := relay.ConfigDefault
	config.Node.Feed.Input = broadcastclient.DefaultTestConfig
	config.Node.Feed.Input.URL = []string{env.L2.FeedURL()}
	config.Node.Feed.Output = wsbroadcastserver.DefaultTestBroadcasterConfig
	config.Node.Feed.Output.Enable = true
	config.Node.Feed.Output.Port = "0"
	config.Chain.ID = env.ChainConfig().ChainID.Uint64()
	errs := make(chan error, 10)
	r, err := relay.NewRelay(&config, errs)
	env.Require(err)
	env.Require(r.Start(env.Ctx))
	env.Cleanup(r.StopAndWait)
	env.Go(func() error {
		select {
		case <-env.Ctx.Done():
			return nil
		case err := <-errs:
			return err
		}
	})
	c.Node.Feed.Input.URL = []string{fmt.Sprintf("ws://%s/feed", r.GetListenerAddr())}
}

func testRunRelayedSequencerFeed(env *systest.Env) {
	env.True(env.Follower().Config().Node.Feed.Input.URL[0] != env.L2.FeedURL(), "the follower reads the sequencer's feed, not the relay")
	env.L2.Info.GenerateAccount("User2")
	tx, _ := env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	env.Follower().WaitForReceipt(tx.Hash())
	env.EqualBig(big.NewInt(1e12), env.Follower().BalanceAt(env.L2.Info.GetAddress("User2")), "follower balance")
}
