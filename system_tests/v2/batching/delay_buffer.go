// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package batching

import (
	"context"
	"errors"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/solgen/go/rollupgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

const (
	delayBufferThreshold          = 200
	dontForceDelayBufferThreshold = 100
)

func delayBufferOptions(threshold uint64) []systest.TestOption {
	return []systest.TestOption{
		systest.WithMultiNode(),
		// The follower must see a tx only once its batch posts, and an external one reads the feed.
		systest.WithoutExternalFollower(),
		systest.WithRollupConfigOverride(func(c *rollupgen.Config) { c.BufferConfig.Threshold = threshold }),
		systest.WithNodeConfigOverride(func(c *arbnode.Config) {
			c.BatchPoster.MaxDelay = time.Hour // set high max-delay so we can test the delay buffer
			// A high poll interval stops continuous polling. The scenario calls MaybePostSequencerBatch itself.
			c.BatchPoster.PollInterval = time.Hour
		}),
	}
}

var delayBufferTests = []systest.Scenario{
	systest.Test(testRunBatchPosterDelayBufferEnabled, delayBufferOptions(delayBufferThreshold)...),
	systest.Test(testRunBatchPosterDelayBufferDisabled, delayBufferOptions(0)...),
	systest.Test(testRunBatchPosterDelayBufferDontForceNonDelayedMessages, delayBufferOptions(dontForceDelayBufferThreshold)...),
}

func testRunBatchPosterDelayBufferEnabled(env *systest.Env) {
	batchPosterDelayBuffer(env, true)
}

func testRunBatchPosterDelayBufferDisabled(env *systest.Env) {
	batchPosterDelayBuffer(env, false)
}

// stopBatchPosterLoop stops the sequencer's posting loop, which would otherwise race the scenario's
// own MaybePostSequencerBatch calls, and returns the poster.
func stopBatchPosterLoop(env *systest.Env) *arbnode.BatchPoster {
	poster := env.L2.Consensus.BatchPoster
	poster.StopAndWait()
	return poster
}

func batchPosterDelayBuffer(env *systest.Env, delayBufferEnabled bool) {
	const messagesPerBatch = 3
	const numBatches = 3
	env.L2.Info.GenerateAccount("User2")
	poster := stopBatchPosterLoop(env)
	wantBatchCount := sequencerInboxBatchCount(env)
	for range numBatches {
		txs := make(types.Transactions, messagesPerBatch)
		for i := range txs {
			txs[i] = env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, common.Big1, nil)
		}
		env.SendSignedTxBatchViaL1(txs)

		requireNoBatchPost(env, poster, "batch posted before the delay buffer threshold")
		_, err := env.Follower().WaitForTx(txs[0], 100*time.Millisecond)
		env.True(errors.Is(err, context.DeadlineExceeded), "expected context-deadline exceeded error, but got: %v", err)
		requireBatchCount(env, wantBatchCount)

		env.L1.AdvanceBlocks(delayBufferThreshold)
		if !delayBufferEnabled {
			requireNoBatchPost(env, poster, "batch posted with the delay buffer disabled")
			requireBatchCount(env, wantBatchCount)
			continue
		}
		// Past the threshold, the delay buffer forces the batch.
		_, err = poster.MaybePostSequencerBatch(env.Ctx)
		env.Require(err)
		for _, tx := range txs {
			env.Follower().EnsureTxSucceeded(tx)
		}
		wantBatchCount++
		requireBatchCount(env, wantBatchCount)
	}
}

func testRunBatchPosterDelayBufferDontForceNonDelayedMessages(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	poster := stopBatchPosterLoop(env)
	initialBatchCount := sequencerInboxBatchCount(env)
	const numTxs = 3
	txs := make(types.Transactions, numTxs)
	for i := range txs {
		txs[i] = env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, common.Big1, nil)
		env.L2.SendTx(txs[i])
	}
	for _, tx := range txs {
		env.L2.EnsureTxSucceeded(tx)
	}
	env.L1.AdvanceBlocks(dontForceDelayBufferThreshold)

	// Even advancing the L1, the batch won't be posted because it doesn't contain a delayed message
	requireNoBatchPost(env, poster, "delay buffer forced a batch with no delayed message")
	requireBatchCount(env, initialBatchCount)

	delayedTx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, common.Big1, nil)
	env.SendSignedTxViaL1(delayedTx)
	env.L1.AdvanceBlocks(dontForceDelayBufferThreshold)
	posted, err := poster.MaybePostSequencerBatch(env.Ctx)
	env.Require(err)
	env.True(posted, "delay buffer did not force a batch holding a delayed message")
	for _, tx := range append(txs, delayedTx) {
		env.Follower().EnsureTxSucceeded(tx)
	}
	requireBatchCount(env, initialBatchCount+1)
}

func requireNoBatchPost(env *systest.Env, poster *arbnode.BatchPoster, msg string) {
	posted, err := poster.MaybePostSequencerBatch(env.Ctx)
	env.Require(err)
	env.True(!posted, msg)
}

func sequencerInboxBatchCount(env *systest.Env) uint64 {
	count, err := env.L1.SequencerInbox().BatchCount(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	return count.Uint64()
}

func requireBatchCount(env *systest.Env, want uint64) {
	env.Equal(want, sequencerInboxBatchCount(env), "sequencer inbox batch count")
}
