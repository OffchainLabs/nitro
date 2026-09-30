// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var rpcActivationTests = []systest.Scenario{
	systest.Test(testRunStylusActivationRefusedOverRPC, systest.MinArbOS(params.ArbosVersion_Stylus)),
	systest.Test(testRunStylusActivationAllowedOverRPCWhenConfigured,
		systest.MinArbOS(params.ArbosVersion_Stylus),
		systest.WithExecConfigOverride(func(c *gethexec.Config) { c.StylusTarget.AllowOffchainActivation = true }),
	),
}

// testRunStylusActivationRefusedOverRPC asserts that a default node refuses the
// activation that gas estimation runs, and still activates the program onchain.
func testRunStylusActivationRefusedOverRPC(env *systest.Env) {
	program := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
	_, err := activateWithEstimate(env, program)
	env.ErrorContains(err, programs.ErrOffchainActivationNotAllowed.Error())
	env.L2.ActivateWasm("Owner", program)
}

// testRunStylusActivationAllowedOverRPCWhenConfigured asserts that a node with
// --execution.stylus-target.allow-offchain-activation serves the estimate.
func testRunStylusActivationAllowedOverRPCWhenConfigured(env *systest.Env) {
	program := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
	tx, err := activateWithEstimate(env, program)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
}

// activateWithEstimate sends an activation with no gas limit, so bind estimates
// one first.
func activateWithEstimate(env *systest.Env, program common.Address) (*types.Transaction, error) {
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	auth.Value = big.NewInt(params.Ether)
	return arbWasm.ActivateProgram(&auth, program)
}
