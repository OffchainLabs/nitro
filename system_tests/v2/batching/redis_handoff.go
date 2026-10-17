// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package batching

import (
	"math/big"
	"time"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// Copy of the unexported arbnode.batchPosterSimpleRedisLockKey.
const batchPosterRedisLockKey = "node.batch-poster.redis-lock.simple-lock-key"

var handoffRedis = systest.NewRedis()

var redisHandoffTests = []systest.Scenario{
	systest.Test(testRunRedisBatchPosterHandoff, parallelPosterOptions(systest.WithPreBuild(handoffRedis))...),
}

func testRunRedisBatchPosterHandoff(env *systest.Env) {
	redis := handoffRedis.Get(env)
	txs, cfg := sequenceTransfersForPosting(env, new(big.Int).Mul(big.NewInt(1e18), big.NewInt(10)))
	cfg.RedisLock.Enable = true
	cfg.RedisUrl = redis.URL
	// The assertions require the lock never to change hands, so the lease has
	// to outlive a post under any scheduling stall. The test expires it.
	cfg.RedisLock.LockoutDuration = time.Minute

	nameA, batchPosterA := "BatchPoster1", newBatchPoster(env, cfg)
	nameB, batchPosterB := "BatchPoster2", newBatchPoster(env, cfg)
	for i := range 3 {
		posted, err := batchPosterA.MaybePostSequencerBatch(env.Ctx)
		env.Require(err, "batch poster %s failed, iter: %d", nameA, i)
		env.True(posted, "batch poster %s should have posted, iter: %d", nameA, i)
		posted, err = batchPosterB.MaybePostSequencerBatch(env.Ctx)
		env.True(!posted, "batch poster %s should not have posted just after %s, iter: %d", nameB, nameA, i)
		// a nil error means B returned early and never reached the lock, leaving the handoff untested
		env.ErrorContains(err, "failed to acquire lock", "batch poster %s, iter: %d", nameB, i)
		if redis.Miniredis != nil {
			redis.Miniredis.FastForward(cfg.RedisLock.LockoutDuration)
		} else {
			// The scenario can't advance a real Redis's clock.
			// Dropping the key stands in for the lease's TTL.
			env.Require(redis.Client.Del(env.Ctx, batchPosterRedisLockKey).Err())
		}
		// the holder's own lockedUntil sits RefreshDuration out and gates AttemptLock
		refreshed := time.Now().Add(cfg.RedisLock.RefreshDuration)
		env.WaitFor("the holder's lock refresh time to pass", func() bool { return time.Now().After(refreshed) })

		// swap posters
		nameA, batchPosterA, nameB, batchPosterB = nameB, batchPosterB, nameA, batchPosterA
	}
	// start one batch poster to post the rest
	batchPosterA.Start(env.Ctx)
	env.Cleanup(batchPosterA.StopAndWait)

	requireFollowerReadTransfers(env, txs)
}
