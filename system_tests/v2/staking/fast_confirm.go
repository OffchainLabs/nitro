// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package staking

import (
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/solgen/go/contractsgen"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var staker = systest.WithFollower(systest.Stakes())

// resolver confirms assertions without posting its own, so the Safe's second owner has a node.
var resolver = systest.WithFollower(systest.Stakes(), systest.Config(func(c *systest.NodeConfig, _ *systest.Env) {
	c.Node.Staker.Strategy = "ResolveNodes"
}))

func init() {
	systest.Test(testRunFastConfirmation, staker, systest.WithFastConfirmation(systest.ValidatorConfirms()))
	systest.Test(testRunWithdrawalNormalConfirmation, systest.Named("FastConfirmationWithdrawal"), staker, systest.WithFastConfirmation(systest.ValidatorConfirms()))
	systest.Test(testRunSafeFastConfirmation, staker, resolver, systest.WithFastConfirmation(systest.SafeConfirms(0)))
	systest.Test(testRunSafeFastConfirmationWithoutQuorum, staker, systest.WithFastConfirmation(systest.SafeConfirms(1)))
}

// testRunFastConfirmation runs with the rollup's confirmation period out of
// reach, so nothing but fast confirmation could move the confirmed assertion.
func testRunFastConfirmation(env *systest.Env) {
	rollup := bindRollup(env)
	genesis := latestConfirmed(env, rollup)
	env.WaitForL1State("an assertion to be fast-confirmed", func() bool {
		return latestConfirmed(env, rollup) != genesis
	})
}

// latestConfirmed reads the confirmed assertion's hash. BOLD identifies an
// assertion by hash rather than by number, leaving change the only comparison.
func latestConfirmed(env *systest.Env, rollup *rollupgen.RollupUserLogic) [32]byte {
	hash, err := rollup.LatestConfirmed(env.L1.CallOpts())
	env.Require(err, "LatestConfirmed")
	return hash
}

// testRunSafeFastConfirmation runs with the rollup's confirmation period out of
// reach, so only the Safe could confirm an assertion.
func testRunSafeFastConfirmation(env *systest.Env) {
	testRunFastConfirmation(env)

	safe := bindSafe(env, bindRollup(env))
	for _, owner := range []string{"Validator", "Validator2"} {
		env.True(safeApprovedBy(env, safe, env.L1.Info.GetAddress(owner)),
			"confirmation happened without %s approving", owner)
	}
}

// testRunSafeFastConfirmationWithoutQuorum runs with the Safe's threshold
// unreachable rather than slow.
func testRunSafeFastConfirmationWithoutQuorum(env *systest.Env) {
	rollup := bindRollup(env)
	safe := bindSafe(env, rollup)
	genesis := latestConfirmed(env, rollup)
	env.WaitForL1State("the sole staker to approve a fast confirmation", func() bool {
		return safeApprovedBy(env, safe, env.L1.Info.GetAddress("Validator"))
	})

	env.L1.AdvanceBlocks(quorumHoldBlocks)
	env.Never("one owner's approval to confirm an assertion", quorumHoldTime, func() bool {
		return latestConfirmed(env, rollup) != genesis
	})
}

// quorumHoldBlocks and quorumHoldTime are how far the parent chain and the wall
// clock move while the without-quorum scenario watches. Empty blocks commit in
// milliseconds, so the time gives the staker's 1s ticks a chance to confirm.
const (
	quorumHoldBlocks = 10
	quorumHoldTime   = 3 * time.Second
)

// safeApprovedBy reports whether owner has approved any fast-confirmation hash
// on the rollup's Safe.
func safeApprovedBy(env *systest.Env, safe *contractsgen.SafeFilterer, owner common.Address) bool {
	it, err := safe.FilterApproveHash(&bind.FilterOpts{Context: env.Ctx}, nil, []common.Address{owner})
	env.Require(err, "FilterApproveHash")
	defer it.Close()
	found := it.Next()
	env.Require(it.Error(), "ApproveHash logs")
	return found
}

func bindSafe(env *systest.Env, rollup *rollupgen.RollupUserLogic) *contractsgen.SafeFilterer {
	address, err := rollup.AnyTrustFastConfirmer(env.L1.CallOpts())
	env.Require(err, "AnyTrustFastConfirmer")
	safe, err := contractsgen.NewSafeFilterer(address, env.L1.Client)
	env.Require(err, "NewSafeFilterer")
	return safe
}

func bindRollup(env *systest.Env) *rollupgen.RollupUserLogic {
	return systest.Bind(env.L1, rollupgen.NewRollupUserLogic, env.L2.Consensus.DeployInfo.Rollup)
}
