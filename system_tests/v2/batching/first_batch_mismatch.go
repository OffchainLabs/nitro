// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package batching

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// firstBatchMismatchOptions turns off the sequencer's own batch poster, because the scenario
// builds one after the bad batch lands. An in-process follower reads only L1, unlike an external one.
func firstBatchMismatchOptions() []systest.TestOption {
	return []systest.TestOption{
		systest.WithMultiNode(),
		systest.WithoutExternalFollower(),
		systest.WithoutChainOwner(),
		systest.WithNodeConfigOverride(func(c *arbnode.Config) { c.BatchPoster.Enable = false }),
	}
}

var firstBatchMismatchTests = []systest.Scenario{
	systest.Test(testRunAllowPostingFirstBatchWhenSequencerMessageCountMismatchEnabled, firstBatchMismatchOptions()...),
	systest.Test(testRunAllowPostingFirstBatchWhenSequencerMessageCountMismatchDisabled, firstBatchMismatchOptions()...),
}

func testRunAllowPostingFirstBatchWhenSequencerMessageCountMismatchEnabled(env *systest.Env) {
	allowPostingFirstBatchWhenSequencerMessageCountMismatch(env, true)
}

func testRunAllowPostingFirstBatchWhenSequencerMessageCountMismatchDisabled(env *systest.Env) {
	allowPostingFirstBatchWhenSequencerMessageCountMismatch(env, false)
}

func allowPostingFirstBatchWhenSequencerMessageCountMismatch(env *systest.Env, enabled bool) {
	// adds a batch to the sequencer inbox with a wrong next message count,
	// should be 2 but it is set to 10
	seqOpts := env.L1.TransactOpts("Sequencer")
	tx, err := env.L1.SequencerInbox().AddSequencerL2Batch(&seqOpts, big.NewInt(1), nil, big.NewInt(1), common.Address{}, big.NewInt(1), big.NewInt(10))
	env.Require(err)
	env.L1.EnsureTxSucceeded(tx)
	// The poster reads the bad batch's metadata from the sequencer's inbox tracker.
	env.L2.WaitForBatchCount(2)

	accountName := "User2"
	env.L2.Info.GenerateAccount(accountName)
	tx = env.L2.Info.PrepareTx("Owner", accountName, env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	env.L2.SendTx(tx)
	env.L2.EnsureTxSucceeded(tx)

	cfg := arbnode.TestBatchPosterConfig
	cfg.Dangerous.AllowPostingFirstBatchWhenSequencerMessageCountMismatch = enabled
	posted, err := newBatchPoster(env, cfg).MaybePostSequencerBatch(env.Ctx)
	follower := env.Follower()
	wantBalance := big.NewInt(0)
	if enabled {
		env.Require(err)
		env.True(posted, "first batch not posted despite the message count mismatch")
		follower.EnsureTxSucceeded(tx)
		wantBalance = big.NewInt(1e12)
	} else {
		// The sequencer inbox rejects the batch at gas estimation.
		env.ErrorContains(err, "execution reverted", "first batch posted despite the message count mismatch (posted %v)", posted)
		_, err = follower.WaitForTx(tx, time.Second*3)
		env.True(errors.Is(err, context.DeadlineExceeded), "tx received by non batch poster node with AllowPostingFirstBatchWhenSequencerMessageCountMismatch disabled (err %v)", err)
	}
	env.EqualBig(wantBalance, follower.BalanceAt(env.L2.Info.GetAddress(accountName)), "follower balance")
}
