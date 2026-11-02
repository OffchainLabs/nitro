// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func init() {
	systest.Test(testRunPermissionedActivation, systest.WithArbOS(params.ArbosVersion_70), withMinedReverts)
	validatedCells("ProgramDeactivation", testRunProgramDeactivation, systest.WithArbOS(params.ArbosVersion_70), withMinedReverts)
	systest.Test(testRunPermissionedActivationUpgrade, systest.WithArbOS(params.ArbosVersion_61), withMinedReverts)
}

var permissionKeccakArgs = append([]byte{0x01}, []byte("permissioned stylus")...)

func testRunPermissionedActivation(env *systest.Env) {
	arbOwner := systest.Bind(env.L2, precompilesgen.NewArbOwner, types.ArbOwnerAddress)
	arbWasm := systest.Bind(env.L2, precompilesgen.NewArbWasm, types.ArbWasmAddress)
	owner := env.L2.TransactOpts("Owner")
	stranger := fundAccount(env, "Stranger")

	program := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
	requireActivationFails(env, "Stranger", program, "ProgramActivationNotPermitted")

	env.L2.Succeeds(arbOwner.RemoveWasmActivator(&owner, owner.From))
	requireActivationFails(env, "Owner", program, "ProgramActivationNotPermitted")
	env.L2.Succeeds(arbOwner.AddWasmActivator(&owner, owner.From))

	env.L2.Succeeds(arbOwner.AddWasmActivator(&owner, stranger))
	isActivator, err := arbWasm.IsActivator(env.L2.CallOpts(), stranger)
	env.Require(err)
	env.True(isActivator, "stranger is an activator")
	activators, err := arbWasm.AllActivators(env.L2.CallOpts())
	env.Require(err)
	env.Len(activators, 2, "activators")
	env.True(slices.Contains(activators, owner.From) && slices.Contains(activators, stranger), "activators %v", activators)

	env.L2.ActivateWasm("Stranger", program)
	requireCall(env, program, permissionKeccakArgs, "")

	env.L2.Succeeds(arbOwner.RemoveWasmActivator(&owner, stranger))
	sameCode := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
	requireActivationFails(env, "Stranger", sameCode, "ProgramUpToDate")
	other := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("storage"))
	requireActivationFails(env, "Stranger", other, "ProgramActivationNotPermitted")

	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	activate, _ := util.NewCallParser(precompilesgen.ArbWasmABI, "activateProgram")
	activation, err := activate(other)
	env.Require(err)
	args := argsForMulticall(vm.CALL, types.ArbWasmAddress, oneEth, activation)
	tx := env.L2.Info.PrepareTxTo("Owner", &multicall, 1e9, oneEth, args)
	env.L2.Reverts(tx, env.L2.TrySend(tx))
	env.L2.Succeeds(arbOwner.AddWasmActivator(&owner, multicall))
	env.L2.Send(env.L2.Info.PrepareTxTo("Owner", &multicall, 1e9, oneEth, args))
	_, err = arbWasm.ProgramVersion(env.L2.CallOpts(), other)
	env.Require(err, "program version after a multicall activation")
}

func testRunProgramDeactivation(env *systest.Env) {
	arbOwner := systest.Bind(env.L2, precompilesgen.NewArbOwner, types.ArbOwnerAddress)
	arbWasm := systest.Bind(env.L2, precompilesgen.NewArbWasm, types.ArbWasmAddress)
	arbWasmCache := systest.Bind(env.L2, precompilesgen.NewArbWasmCache, types.ArbWasmCacheAddress)
	owner := env.L2.TransactOpts("Owner")
	fundAccount(env, "Stranger")
	deactivator := fundAccount(env, "Deactivator")
	env.L2.Succeeds(arbOwner.AddWasmDeactivator(&owner, deactivator))

	program := env.L2.DeployWasm("Owner", systest.RustProgram("keccak"))
	sameCode := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
	codehash := crypto.Keccak256Hash(env.L2.CodeAt(program, nil))
	env.L2.Succeeds(arbWasmCache.CacheProgram(&owner, program))
	requireCall(env, sameCode, permissionKeccakArgs, "")

	requireDeactivationFails(env, arbWasm, "Stranger", codehash)

	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	deactivate, _ := util.NewCallParser(precompilesgen.ArbWasmABI, "deactivateCodehash")
	legacyError, _ := util.NewCallParser(precompilesgen.ArbDebugABI, "legacyError")
	deactivation, err := deactivate(codehash)
	env.Require(err)
	revert, err := legacyError()
	env.Require(err)
	args := argsForMulticall(vm.CALL, types.ArbWasmAddress, nil, deactivation)
	_, err = env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{From: owner.From, To: &multicall, Data: args}, nil)
	env.True(err != nil, "multicall deactivated a program before it was a deactivator")
	env.L2.Succeeds(arbOwner.AddWasmDeactivator(&owner, multicall))
	env.L2.CallContract(ethereum.CallMsg{From: owner.From, To: &multicall, Data: args}, nil)
	args = multicallAppend(args, vm.CALL, types.ArbDebugAddress, revert)
	tx := env.L2.Info.PrepareTxTo("Owner", &multicall, 1e9, nil, args)
	env.L2.Reverts(tx, env.L2.TrySend(tx))
	requireCall(env, program, permissionKeccakArgs, "")
	cached, err := arbWasmCache.CodehashIsCached(env.L2.CallOpts(), codehash)
	env.Require(err)
	env.True(cached, "program cached after a reverted deactivation")

	deactivatorAuth := env.L2.TransactOpts("Deactivator")
	receipt := env.L2.Succeeds(arbWasm.DeactivateCodehash(&deactivatorAuth, codehash))
	env.Len(receipt.Logs, 1, "deactivation logs")
	event, err := arbWasm.ParseProgramDeactivated(*receipt.Logs[0])
	env.Require(err)
	env.Equal(deactivator, event.Deactivator, "deactivator in the event")
	env.Equal(codehash, common.Hash(event.Codehash), "codehash in the event")

	requireCall(env, program, permissionKeccakArgs, "ProgramNotActivated")
	requireCall(env, sameCode, permissionKeccakArgs, "ProgramNotActivated")
	cached, err = arbWasmCache.CodehashIsCached(env.L2.CallOpts(), codehash)
	env.Require(err)
	env.True(!cached, "program cached after deactivation")
	_, err = arbWasm.ProgramVersion(env.L2.CallOpts(), program)
	env.ErrorContains(err, "ProgramNotActivated", "program version after deactivation")

	requireActivationFails(env, "Stranger", program, "ProgramActivationNotPermitted")
	env.L2.ActivateWasm("Owner", program)
	requireCall(env, program, permissionKeccakArgs, "")

	env.L2.Succeeds(arbOwner.RemoveWasmDeactivator(&owner, deactivator))
	requireDeactivationFails(env, arbWasm, "Deactivator", codehash)
	requireCall(env, program, permissionKeccakArgs, "")
}

func testRunPermissionedActivationUpgrade(env *systest.Env) {
	arbOwner := systest.Bind(env.L2, precompilesgen.NewArbOwner, types.ArbOwnerAddress)
	arbWasm := systest.Bind(env.L2, precompilesgen.NewArbWasm, types.ArbWasmAddress)
	owner := env.L2.TransactOpts("Owner")
	fundAccount(env, "Stranger")

	before := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
	env.L2.ActivateWasm("Stranger", before)
	_, err := arbWasm.AllActivators(env.L2.CallOpts())
	env.True(err != nil, "AllActivators before ArbOS 70")
	_, err = arbOwner.AddWasmActivator(&owner, owner.From)
	env.True(err != nil, "AddWasmActivator before ArbOS 70")

	upgradeArbOS(env, params.ArbosVersion_70)

	requireCall(env, before, permissionKeccakArgs, "")
	activators, err := arbWasm.AllActivators(env.L2.CallOpts())
	env.Require(err)
	env.Len(activators, 0, "activators after the upgrade")
	deactivators, err := arbWasm.AllDeactivators(env.L2.CallOpts())
	env.Require(err)
	env.Len(deactivators, 0, "deactivators after the upgrade")

	after := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("storage"))
	requireActivationFails(env, "Stranger", after, "ProgramActivationNotPermitted")
	requireActivationFails(env, "Owner", after, "ProgramActivationNotPermitted")
	env.L2.Succeeds(arbOwner.AddWasmActivator(&owner, owner.From))
	env.L2.ActivateWasm("Owner", after)
}

func fundAccount(env *systest.Env, name string) common.Address {
	env.L2.Info.GenerateAccount(name)
	env.L2.TransferBalance("Owner", name, new(big.Int).Mul(oneEth, big.NewInt(10)))
	return env.L2.Info.GetAddress(name)
}

func requireActivationFails(env *systest.Env, from string, program common.Address, reason string) {
	tx := env.L2.ActivateWasmTx(from, program)
	receipt := env.L2.Reverts(tx, nil)
	env.ErrorContains(arbutil.DetailTxError(env.Ctx, env.L2.Client, tx, receipt), reason)
}

func requireDeactivationFails(env *systest.Env, arbWasm *precompilesgen.ArbWasm, from string, codehash common.Hash) {
	auth := env.L2.TransactOpts(from)
	auth.GasLimit = 32_000_000
	tx, err := arbWasm.DeactivateCodehash(&auth, codehash)
	receipt := env.L2.Reverts(tx, err)
	env.ErrorContains(arbutil.DetailTxError(env.Ctx, env.L2.Client, tx, receipt), "ProgramDeactivationNotPermitted")
}
