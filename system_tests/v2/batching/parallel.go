// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package batching

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var parallelPosterRedis = systest.NewRedis()

// parallelPosterOptions leaves posting to the scenario's own batch posters, whose batches an
// in-process follower reads from L1.
func parallelPosterOptions(opts ...systest.TestOption) []systest.TestOption {
	return append([]systest.TestOption{
		systest.WithMultiNode(),
		systest.WithoutExternalFollower(),
		systest.WithNodeConfigOverride(func(c *arbnode.Config) { c.BatchPoster.Enable = false }),
		systest.WithPreBuild(externalSigner),
	}, opts...)
}

var parallelTests = []systest.Scenario{
	systest.Test(testRunBatchPosterParallel, parallelPosterOptions()...),
	systest.Test(testRunRedisBatchPosterParallel, parallelPosterOptions(systest.WithPreBuild(parallelPosterRedis))...),
	systest.Test(testRunRedisBatchPosterParallelWithRedisLock, parallelPosterOptions(systest.WithPreBuild(parallelPosterRedis))...),
}

func testRunBatchPosterParallel(env *systest.Env) {
	batchPosterParallel(env, nil, false)
}

func testRunRedisBatchPosterParallel(env *systest.Env) {
	batchPosterParallel(env, parallelPosterRedis.Get(env), false)
}

func testRunRedisBatchPosterParallelWithRedisLock(env *systest.Env) {
	batchPosterParallel(env, parallelPosterRedis.Get(env), true)
}

func batchPosterParallel(env *systest.Env, redis *systest.Redis, useRedisLock bool) {
	srv := externalSigner.Get(env)
	env.L2.Info.GenerateAccount("User2")
	authorizeBatchPoster(env, srv.Address, big.NewInt(1e18))

	var txs []*types.Transaction
	for range 100 {
		tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, common.Big1, nil)
		txs = append(txs, tx)
		env.L2.SendTx(tx)
	}
	for _, tx := range txs {
		env.L2.EnsureTxSucceeded(tx)
	}

	firstTxData, err := txs[0].MarshalBinary()
	env.Require(err)
	cfg := externalSignerConfig(env, arbnode.TestBatchPosterConfig, srv)
	cfg.MaxCalldataBatchSize = len(firstTxData) * 2
	cfg.RedisLock.Enable = useRedisLock
	parallelBatchPosters := 1
	if redis != nil {
		cfg.RedisUrl = redis.URL
		parallelBatchPosters = 4
	}
	for range parallelBatchPosters {
		poster := newBatchPoster(env, cfg)
		poster.Start(env.Ctx)
		env.Cleanup(poster.StopAndWait)
	}

	lastTxHash := txs[len(txs)-1].Hash()
	follower := env.Follower()
	env.WaitForL1State("follower to read the batch holding the last tx", func() bool {
		_, err := follower.Client.TransactionReceipt(env.Ctx, lastTxHash)
		return err == nil
	})
	l2balance := follower.BalanceAt(env.L2.Info.GetAddress("User2"))
	env.True(l2balance.Sign() != 0, "Unexpected zero balance")
}
