// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package smoketest

import (
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"

	"github.com/offchainlabs/nitro/solgen/go/rollupgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

const overriddenMinimumAssertionPeriod = 7

var rollupDeployTests = []systest.Scenario{
	systest.Test(testRunRollupConfigOverride,
		systest.WithL1(),
		systest.WithStateScheme(systest.StateSchemeHash),
		systest.WithRollupConfigOverride(func(cfg *rollupgen.Config) {
			cfg.MinimumAssertionPeriod = big.NewInt(overriddenMinimumAssertionPeriod)
		})),
}

func testRunRollupConfigOverride(env *systest.Env) {
	rollup, err := rollupgen.NewRollupUserLogic(env.L2.Consensus.DeployInfo.Rollup, env.L1.Client)
	env.Require(err)
	period, err := rollup.MinimumAssertionPeriod(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.EqualBig(big.NewInt(overriddenMinimumAssertionPeriod), period)
}
