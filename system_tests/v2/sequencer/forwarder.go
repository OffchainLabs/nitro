// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"context"
	"math/big"
	"sync/atomic"
	"time"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var forwarderTests = []systest.Scenario{
	systest.Test(testRunStaticForwarder, noBatchPoster, systest.WithRPCEndpoints(),
		systest.WithL1(), systest.WithFollower(systest.FollowerExecConfig(func(c *gethexec.Config, env *systest.Env) {
			c.ForwardingTarget = env.L2.HTTPEndpoint()
		}))),
	systest.Test(testRunSetForwardToWhilePaused, noBatchPoster, systest.WithRPCEndpoints(), systest.WithoutChainOwner(),
		systest.WithL1(), systest.WithFollower(systest.Sequences(),
			systest.FollowerExecConfig(func(c *gethexec.Config, _ *systest.Env) {
				c.Sequencer.MaxBlockSpeed = 100 * time.Millisecond
			}))),
}

var noBatchPoster = systest.WithNodeConfigOverride(func(c *arbnode.Config) { c.BatchPoster.Enable = false })

func testRunStaticForwarder(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	user2 := env.L2.Info.GetAddress("User2")
	amount := big.NewInt(1e12)
	tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, amount, nil)
	env.Require(env.Follower().TrySend(tx))

	env.L2.Succeeds(tx, nil)
	env.EqualBig(amount, env.L2.BalanceAt(user2), "sequencer balance")
	env.Follower().RequireNoReceipt(tx)
	env.EqualBig(big.NewInt(0), env.Follower().BalanceAt(user2), "forwarder balance")
}

func testRunSetForwardToWhilePaused(env *systest.Env) {
	env.L2.ExecNode.Pause()
	env.L2.Info.GenerateAccount("User2")
	user2 := env.L2.Info.GetAddress("User2")
	tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, big.NewInt(1e12), nil)

	env.ErrorContains(env.L2.Client.SendTransaction(env.Ctx, tx), context.DeadlineExceeded.Error(),
		"a paused sequencer with no forwarder accepted the tx")

	sequencer := env.L2.ExecNode.Sequencer
	queuedBefore := sequencer.QueuedTxCount()
	var sent atomic.Bool
	var sendErr error
	g := env.Group()
	g.Go(func(ctx context.Context) error {
		defer sent.Store(true)
		sendErr = env.L2.Client.SendTransaction(ctx, tx)
		return sendErr
	})
	// A resend that reaches the sequencer after ForwardTo skips the queue this scenario drains.
	// queuedBefore counts the tx that the timed-out send above left in the queue.
	env.WaitFor("the resent tx in the sequencer queue", func() bool {
		return sent.Load() || sequencer.QueuedTxCount() > queuedBefore
	})
	if sent.Load() {
		env.True(false, "the resent tx left the paused sequencer with result %v instead of staying in the queue", sendErr)
	}
	env.Require(env.L2.ExecNode.ForwardTo(env.Follower().HTTPEndpoint()), "ForwardTo")
	g.Wait()

	env.L2.RequireNoReceipt(tx)
	env.EqualBig(big.NewInt(0), env.L2.BalanceAt(user2), "paused sequencer balance")
	env.Follower().Succeeds(tx, nil)
	env.EqualBig(big.NewInt(1e12), env.Follower().BalanceAt(user2), "second sequencer balance")
}
