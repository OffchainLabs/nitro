// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var forwarderTests = []systest.Scenario{
	systest.Test(testRunStaticForwarder, noBatchPoster, systest.WithRPCEndpoints(),
		systest.WithMultiNode(systest.FollowerExecConfig(func(c *gethexec.Config, env *systest.Env) {
			c.ForwardingTarget = env.L2.Stack.HTTPEndpoint()
		}))),
	systest.Test(testRunSetForwardToWhilePaused, noBatchPoster, systest.WithRPCEndpoints(), systest.WithoutChainOwner(),
		systest.WithMultiNode(
			systest.FollowerNodeConfig(func(c *arbnode.Config, _ *systest.Env) {
				c.Sequencer = true
				c.Dangerous.NoSequencerCoordinator = true
				c.DelayedSequencer = arbnode.TestDelayedSequencerConfig
			}),
			systest.FollowerExecConfig(func(c *gethexec.Config, _ *systest.Env) {
				c.Sequencer.Enable = true
				c.Sequencer.MaxBlockSpeed = 100 * time.Millisecond
			}))),
}

var noBatchPoster = systest.WithNodeConfigOverride(func(c *arbnode.Config) { c.BatchPoster.Enable = false })

func testRunStaticForwarder(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	user2 := env.L2.Info.GetAddress("User2")
	amount := big.NewInt(1e12)
	tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, amount, nil)
	env.Follower().SendTx(tx)

	env.L2.EnsureTxSucceeded(tx)
	env.EqualBig(amount, env.L2.BalanceAt(user2), "sequencer balance")
	requireNotIncluded(env, env.Follower(), tx)
	env.EqualBig(big.NewInt(0), env.Follower().BalanceAt(user2), "forwarder balance")
}

func testRunSetForwardToWhilePaused(env *systest.Env) {
	env.L2.ExecNode.Pause()
	env.L2.Info.GenerateAccount("User2")
	user2 := env.L2.Info.GetAddress("User2")
	tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, big.NewInt(1e12), nil)

	env.ErrorContains(env.L2.Client.SendTransaction(env.Ctx, tx), context.DeadlineExceeded.Error(),
		"a paused sequencer with no forwarder accepted the tx")

	g := env.Group()
	g.Go(func(ctx context.Context) error { return env.L2.Client.SendTransaction(ctx, tx) })
	// Give the tx time to reach the paused sequencer's queue before forwarding starts.
	time.Sleep(time.Second)
	env.Require(env.L2.ExecNode.ForwardTo(env.Follower().Stack.HTTPEndpoint()), "ForwardTo")
	g.Wait()

	requireNotIncluded(env, env.L2, tx)
	env.EqualBig(big.NewInt(0), env.L2.BalanceAt(user2), "paused sequencer balance")
	env.Follower().EnsureTxSucceeded(tx)
	env.EqualBig(big.NewInt(1e12), env.Follower().BalanceAt(user2), "second sequencer balance")
}

// requireNotIncluded fails if h returns a receipt for tx within a few seconds.
// RequireNoReceipt waits on tx indexing, which a node still at genesis never finishes.
func requireNotIncluded(env *systest.Env, h *systest.L2Handle, tx *types.Transaction) {
	_, err := h.WaitForTx(tx, 3*time.Second)
	env.True(errors.Is(err, context.DeadlineExceeded), "tx %s included (err %v)", tx.Hash(), err)
}
