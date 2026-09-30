// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"math"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbcompress"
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
	program := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
	requireActivationGas(env, arbWasm, 0)

	setActivationGas(env, arbOwner, math.MaxUint64)
	requireActivationGas(env, arbWasm, math.MaxUint64)
	env.L2.EnsureTxFailed(env.L2.ActivateWasmTx("Owner", program))

	setActivationGas(env, arbOwner, 0)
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

// testRunStylusActivationGasCharge asserts that activation charges exactly the
// configured activation gas on top of what activating the same module costs without it.
func testRunStylusActivationGasCharge(env *systest.Env) {
	const extraGas = uint64(1_000_000)
	arbOwner, arbWasm := bindActivationGas(env)
	wasm := systest.RustProgram("keccak")
	requireActivationGas(env, arbWasm, 0)
	baseline := env.L2.ActivateWasm("Owner", deployUnactivatedWithDictionary(env, wasm, arbcompress.EmptyDictionary))

	setActivationGas(env, arbOwner, extraGas)
	requireActivationGas(env, arbWasm, extraGas)
	charged := env.L2.ActivateWasm("Owner", deployUnactivatedWithDictionary(env, wasm, arbcompress.StylusProgramDictionary))
	env.Equal(baseline.GasUsedForL2()+extraGas, charged.GasUsedForL2(), "activation gas used")
}

// deployUnactivatedWithDictionary deploys a .wasm file compressed with dict.
// Each dictionary gives the same module its own code hash to activate.
func deployUnactivatedWithDictionary(env *systest.Env, file string, dict arbcompress.Dictionary) common.Address {
	wasm, err := os.ReadFile(file)
	env.Require(err)
	compressed, err := arbcompress.Compress(wasm, arbcompress.LEVEL_WELL, dict)
	env.Require(err)
	return env.L2.DeployCode("Owner", append(state.NewStylusPrefix(byte(dict)), compressed...))
}

func bindActivationGas(env *systest.Env) (*precompilesgen.ArbOwner, *precompilesgen.ArbWasm) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, env.L2.Client)
	env.Require(err)
	return arbOwner, arbWasm
}

func setActivationGas(env *systest.Env, arbOwner *precompilesgen.ArbOwner, gas uint64) {
	auth := env.L2.TransactOpts("Owner")
	tx, err := arbOwner.SetWasmActivationGas(&auth, gas)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
}

func requireActivationGas(env *systest.Env, arbWasm *precompilesgen.ArbWasm, want uint64) {
	got, err := arbWasm.ActivationGas(nil)
	env.Require(err)
	env.Equal(want, got, "ArbWasm.ActivationGas")
}
