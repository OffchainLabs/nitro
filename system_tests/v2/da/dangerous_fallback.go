// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package da

import (
	"errors"

	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func init() {
	systest.Test(testRunDangerousAlwaysFallbackSyncingFatalsOnAnyTrustBatch, systest.WithDA(systest.DAAnyTrust),
		systest.WithFollower(systest.ExpectsFatal(), systest.Config(func(c *systest.NodeConfig, _ *systest.Env) {
			c.Node.Dangerous.AlwaysFallbackToParentChainDA = true
			// `WithDA` gives every node the committee's REST reader, so it's turned off to make the
			// follower halt on the batch instead of reading it.
			c.Node.DA.AnyTrust.RestAggregator.Enable = false
		})))
}

func testRunDangerousAlwaysFallbackSyncingFatalsOnAnyTrustBatch(env *systest.Env) {
	err := env.Follower().WaitForFatal()
	env.ErrorIs(err, daprovider.ErrAnyTrustRequiresFallback)
	var typed *daprovider.AnyTrustRequiresFallbackError
	env.True(errors.As(err, &typed), "the fatal doesn't wrap *AnyTrustRequiresFallbackError: %v", err)
	env.ErrorContains(err, "inbox reader:")
	env.Logf("the follower fataled on batch %d: %v", typed.BatchNum, err)
}
