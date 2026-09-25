// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package staking

import (
	"github.com/ethereum/go-ethereum/accounts/abi/bind"

	"github.com/offchainlabs/nitro/solgen/go/rollupgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var fastConfirmTests = []systest.Scenario{
	systest.Test(testRunFastConfirmation, systest.WithStakingValidation(), systest.WithFastConfirmation()),
	systest.Test(testRunWithdrawalNormalConfirmation, systest.Named("FastConfirmationWithdrawal"),
		systest.WithStakingValidation(), systest.WithFastConfirmation()),
}

// testRunFastConfirmation asserts that the staker confirms an assertion through
// the fast-confirmation path. The rollup's confirmation period is far out of
// reach here. Nothing else could have moved the confirmed assertion.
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
	hash, err := rollup.LatestConfirmed(&bind.CallOpts{Context: env.Ctx})
	env.Require(err, "LatestConfirmed")
	return hash
}
