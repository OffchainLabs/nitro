// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package staking

import (
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/solgen/go/contractsgen"
	"github.com/offchainlabs/nitro/solgen/go/rollupgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var fastConfirmTests = []systest.Scenario{
	systest.Test(testRunFastConfirmation, systest.WithStakingValidation(), systest.WithFastConfirmation()),
	systest.Test(testRunFastConfirmationWithdrawal, systest.WithStakingValidation(), systest.WithFastConfirmation()),
	systest.Test(testRunSafeFastConfirmation, systest.WithStakingValidation(), systest.WithSafeFastConfirmation()),
	systest.Test(testRunSafeFastConfirmationWithoutQuorum, systest.WithStakingValidation(), systest.WithSafeFastConfirmationWithoutQuorum()),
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

// testRunFastConfirmationWithdrawal is a separate func because RunScenarios
// matches by func pointer. A func shared with TestWithdrawal would run in both.
func testRunFastConfirmationWithdrawal(env *systest.Env) {
	testRunWithdrawalNormalConfirmation(env)
}

// latestConfirmed reads the confirmed assertion's hash. BOLD identifies an
// assertion by hash rather than by number, leaving change the only comparison.
func latestConfirmed(env *systest.Env, rollup *rollupgen.RollupUserLogic) [32]byte {
	hash, err := rollup.LatestConfirmed(&bind.CallOpts{Context: env.Ctx})
	env.Require(err, "LatestConfirmed")
	return hash
}

// testRunSafeFastConfirmation runs with the rollup's confirmation period out of
// reach, so only the Safe could confirm an assertion.
func testRunSafeFastConfirmation(env *systest.Env) {
	rollup := bindRollup(env)
	safe := bindSafe(env, rollup)
	genesis := latestConfirmed(env, rollup)
	env.WaitForL1State("the Safe to fast-confirm an assertion", func() bool {
		return latestConfirmed(env, rollup) != genesis
	})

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
	env.Equal(genesis, latestConfirmed(env, rollup), "one owner's approval confirmed an assertion")
}

// quorumHoldBlocks is how far the parent chain moves while the without-quorum
// scenario watches for a confirmation that must not arrive.
const quorumHoldBlocks = 10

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
	address, err := rollup.AnyTrustFastConfirmer(&bind.CallOpts{Context: env.Ctx})
	env.Require(err, "AnyTrustFastConfirmer")
	safe, err := contractsgen.NewSafeFilterer(address, env.L1.Client)
	env.Require(err, "NewSafeFilterer")
	return safe
}
