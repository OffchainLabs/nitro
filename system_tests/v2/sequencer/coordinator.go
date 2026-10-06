// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"math/big"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/redisutil"
	"github.com/offchainlabs/nitro/wsbroadcastserver"
)

var oldCoordinatorRedis, newCoordinatorRedis = systest.NewRedis(), systest.NewRedis()

var coordinatorTests = []systest.Scenario{
	systest.Test(testRunRedisSwitchover, noBatchPoster,
		systest.WithMultiNode(systest.FollowerSequences(),
			systest.FollowerNodeConfig(func(c *arbnode.Config, _ *systest.Env) {
				c.Feed.Output = wsbroadcastserver.DefaultTestBroadcasterConfig
				c.Feed.Output.Enable = true
			})),
		systest.WithSeqCoordinator(oldCoordinatorRedis, systest.CoordinatorSwitchTo(newCoordinatorRedis))),
}

func testRunRedisSwitchover(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")

	verifyTxIsProcessed(env, 1e12)

	env.Require(oldCoordinatorRedis.Get(env).Client.Set(env.Ctx, redisutil.CHOSENSEQ_KEY, redisutil.SWITCHED_REDIS, redis.KeepTTL).Err())

	verifyTxIsProcessed(env, 1e12*2)

	newRedis := newCoordinatorRedis.Get(env).Client
	env.WaitFor("a sequencer chosen in the new Redis", func() bool {
		return newRedis.Exists(env.Ctx, redisutil.CHOSENSEQ_KEY).Val() == 1
	})

	verifyTxIsProcessed(env, 1e12*3)
}

func verifyTxIsProcessed(env *systest.Env, balance int64) {
	tx, _ := env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))

	_, err := env.Follower().WaitForTx(tx, 5*time.Second)
	env.Require(err)
	env.EqualBig(big.NewInt(balance), env.Follower().BalanceAt(env.L2.Info.GetAddress("User2")), "follower balance")
}
