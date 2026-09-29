// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"math"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var activationGasTests = []systest.Scenario{
	systest.Test(testRunStylusActivationGasBlocking, systest.MinArbOS(params.ArbosVersion_59)),
	systest.Test(testRunStylusActivationGasVersionGating,
		systest.WithArbOS(params.ArbosVersion_51),
		// The sequencer would otherwise refuse the gated call's cheap revert instead of mining it.
		systest.WithExecConfigOverride(func(c *gethexec.Config) { c.Sequencer.MaxRevertGasReject = 0 }),
	),
	systest.Test(testRunStylusActivationGasCharge, systest.MinArbOS(params.ArbosVersion_59)),
}

// testRunStylusActivationGasBlocking asserts that SetWasmActivationGas and ActivationGas
// round-trip, that an unaffordable activation gas blocks activation, and that resetting
// the activation gas to zero allows activation again.
func testRunStylusActivationGasBlocking(env *systest.Env) {
	arbOwner, arbWasm := bindActivationGas(env)
	auth := env.L2.TransactOpts("Owner")
	program := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
	requireActivationGas(env, arbWasm, 0)

	tx, err := arbOwner.SetWasmActivationGas(&auth, math.MaxUint64)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	requireActivationGas(env, arbWasm, math.MaxUint64)
	env.L2.EnsureTxFailed(env.L2.ActivateWasmTx("Owner", program))

	tx, err = arbOwner.SetWasmActivationGas(&auth, 0)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	env.L2.ActivateWasm("Owner", program)
}

// testRunStylusActivationGasVersionGating asserts that SetWasmActivationGas and
// ActivationGas are unavailable before ArbOS 59.
func testRunStylusActivationGasVersionGating(env *systest.Env) {
	arbOwner, arbWasm := bindActivationGas(env)
	auth := env.L2.TransactOpts("Owner")
	// Estimation fails on a call that reverts.
	auth.GasLimit = 32_000_000
	tx, err := arbOwner.SetWasmActivationGas(&auth, 1_000_000)
	env.Require(err)
	env.L2.EnsureTxFailed(tx)

	_, err = arbWasm.ActivationGas(nil)
	env.True(err != nil, "ActivationGas succeeded before ArbOS 59")
}

// testRunStylusActivationGasCharge asserts that activation charges a nonzero activation
// gas on top of the fixed activation cost.
func testRunStylusActivationGasCharge(env *systest.Env) {
	const (
		extraGas = uint64(1_000_000)
		// Keep in sync with the fixed burn in ArbWasm.ActivateProgram.
		fixedActivationCost = uint64(1_659_168)
	)
	arbOwner, arbWasm := bindActivationGas(env)
	auth := env.L2.TransactOpts("Owner")
	tx, err := arbOwner.SetWasmActivationGas(&auth, extraGas)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	requireActivationGas(env, arbWasm, extraGas)

	program := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
	receipt := env.L2.ActivateWasm("Owner", program)
	env.True(receipt.GasUsedForL2() >= extraGas+fixedActivationCost,
		"activation used %d gas, want at least %d", receipt.GasUsedForL2(), extraGas+fixedActivationCost)
}

func bindActivationGas(env *systest.Env) (*precompilesgen.ArbOwner, *precompilesgen.ArbWasm) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, env.L2.Client)
	env.Require(err)
	return arbOwner, arbWasm
}

func requireActivationGas(env *systest.Env, arbWasm *precompilesgen.ArbWasm, want uint64) {
	got, err := arbWasm.ActivationGas(nil)
	env.Require(err)
	env.Equal(want, got, "ArbWasm.ActivationGas")
}
