// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"math/big"

	"github.com/redis/go-redis/v9"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/redisutil"
)

var oldCoordinatorRedis, newCoordinatorRedis = systest.NewRedis(), systest.NewRedis()
var priorityRedis = systest.NewRedis()

func init() {
	systest.Test(testRunRedisSwitchover, noBatchPoster,
		systest.WithL1(), systest.WithFollower(systest.Sequences()),
		systest.WithSeqCoordinator(oldCoordinatorRedis, systest.CoordinatorSwitchTo(newCoordinatorRedis)))
	systest.Test(testRunCoordinatorPriorityRewrite, noBatchPoster,
		systest.WithL1(), systest.WithFollower(systest.Sequences()),
		systest.WithSeqCoordinator(priorityRedis))
}

func testRunCoordinatorPriorityRewrite(env *systest.Env) {
	standby := env.Follower()
	env.L2.Info.GenerateAccount("User2")
	user2 := env.L2.Info.GetAddress("User2")
	amount := big.NewInt(1e12)

	tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, amount, nil)
	env.Require(standby.TrySend(tx))
	env.L2.Succeeds(tx, nil)

	env.SetCoordinatorPriorities(standby, env.L2)
	env.WaitForChosenSequencer(standby)
	tx = env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, amount, nil)
	env.Require(env.L2.TrySend(tx))
	standby.Succeeds(tx, nil)
	env.EqualBig(new(big.Int).Mul(amount, big.NewInt(2)), standby.BalanceAt(user2), "balance on the new chosen sequencer")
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

	env.Follower().WaitForReceipt(tx.Hash())
	env.EqualBig(big.NewInt(balance), env.Follower().BalanceAt(env.L2.Info.GetAddress("User2")), "follower balance")
}
