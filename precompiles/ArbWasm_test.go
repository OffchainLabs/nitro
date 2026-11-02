// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package precompiles

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

func newArbWasmTestEVM(t *testing.T, version uint64, owner common.Address) *vm.EVM {
	t.Helper()
	chainConfig := devTestChainConfigAt(version)
	evm := newMockEVMForTestingWithConfigs(chainConfig, chainConfig)
	evm.ProcessingHook = arbos.NewTxProcessor(evm, &core.Message{TxRunContext: core.NewMessageCommitContext(nil)})
	Require(t, testContext(owner, evm).State.ChainOwners().Add(owner))
	return evm
}

func builtArbWasm(t *testing.T) *ArbWasm {
	t.Helper()
	arbWasm, ok := Precompiles()[types.ArbWasmAddress].Precompile().implementer.Interface().(*ArbWasm)
	if !ok {
		Fail(t, "ArbWasm precompile has the wrong type")
	}
	return arbWasm
}

func builtArbOwner(t *testing.T) *ArbOwner {
	t.Helper()
	arbOwner, ok := Precompiles()[types.ArbOwnerAddress].Precompile().implementer.Interface().(*ArbOwner)
	if !ok {
		Fail(t, "ArbOwner precompile has the wrong type")
	}
	return arbOwner
}

func requireSameError(t *testing.T, got, want error) {
	t.Helper()
	if got == nil || got.Error() != want.Error() {
		Fail(t, "got error", got, "want", want)
	}
}

func TestArbWasmActivators(t *testing.T) {
	owner := testhelpers.RandomAddress()
	evm := newArbWasmTestEVM(t, params.ArbosVersion_70, owner)
	arbOwner := builtArbOwner(t)
	arbWasm := builtArbWasm(t)
	callCtx := testContext(owner, evm)
	account := testhelpers.RandomAddress()

	Require(t, arbOwner.AddWasmActivator(callCtx, evm, account))
	Require(t, arbOwner.AddWasmDeactivator(callCtx, evm, account))
	isActivator, err := arbWasm.IsActivator(callCtx, evm, account)
	Require(t, err)
	isDeactivator, err := arbWasm.IsDeactivator(callCtx, evm, account)
	Require(t, err)
	activators, err := arbWasm.AllActivators(callCtx, evm)
	Require(t, err)
	deactivators, err := arbWasm.AllDeactivators(callCtx, evm)
	Require(t, err)
	if !isActivator || !isDeactivator || len(activators) != 1 || activators[0] != account || len(deactivators) != 1 || deactivators[0] != account {
		Fail(t, "account was not added", isActivator, isDeactivator, activators, deactivators)
	}

	Require(t, arbOwner.RemoveWasmActivator(callCtx, evm, account))
	Require(t, arbOwner.RemoveWasmDeactivator(callCtx, evm, account))
	if arbOwner.RemoveWasmActivator(callCtx, evm, account) == nil {
		Fail(t, "removing a non-activator must fail")
	}
	if arbOwner.RemoveWasmDeactivator(callCtx, evm, account) == nil {
		Fail(t, "removing a non-deactivator must fail")
	}
	isActivator, err = arbWasm.IsActivator(callCtx, evm, account)
	Require(t, err)
	isDeactivator, err = arbWasm.IsDeactivator(callCtx, evm, account)
	Require(t, err)
	if isActivator || isDeactivator {
		Fail(t, "account was not removed", isActivator, isDeactivator)
	}
}

func TestArbWasmPermissionedActivation(t *testing.T) {
	owner := testhelpers.RandomAddress()
	activator := testhelpers.RandomAddress()
	stranger := testhelpers.RandomAddress()
	program := testhelpers.RandomAddress()
	arbOwner := builtArbOwner(t)
	arbWasm := builtArbWasm(t)

	for _, test := range []struct {
		name    string
		version uint64
		caller  common.Address
		want    error
	}{
		{"ArbOS 70 stranger", params.ArbosVersion_70, stranger, arbWasm.ProgramActivationNotPermittedError(stranger)},
		{"ArbOS 70 activator", params.ArbosVersion_70, activator, arbWasm.ProgramNotWasmError()},
		{"ArbOS 70 chain owner", params.ArbosVersion_70, owner, arbWasm.ProgramActivationNotPermittedError(owner)},
		{"ArbOS 60 stranger", params.ArbosVersion_60, stranger, arbWasm.ProgramNotWasmError()},
	} {
		t.Run(test.name, func(t *testing.T) {
			evm := newArbWasmTestEVM(t, test.version, owner)
			evm.StateDB.SetCode(program, []byte{byte(vm.STOP)}, tracing.CodeChangeUnspecified)
			if test.version >= params.ArbosVersion_70 {
				Require(t, arbOwner.AddWasmActivator(testContext(owner, evm), evm, activator))
			}
			_, _, err := arbWasm.ActivateProgram(testContext(test.caller, evm), evm, new(big.Int), program)
			requireSameError(t, err, test.want)
		})
	}
}

func TestArbWasmDeactivateCodehash(t *testing.T) {
	owner := testhelpers.RandomAddress()
	deactivator := testhelpers.RandomAddress()
	stranger := testhelpers.RandomAddress()
	evm := newArbWasmTestEVM(t, params.ArbosVersion_70, owner)
	arbOwner := builtArbOwner(t)
	arbWasm := builtArbWasm(t)
	Require(t, arbOwner.AddWasmDeactivator(testContext(owner, evm), evm, deactivator))
	codehash := common.Hash{1}

	for _, caller := range []common.Address{owner, deactivator} {
		err := arbWasm.DeactivateCodehash(testContext(caller, evm), evm, codehash)
		requireSameError(t, err, arbWasm.ProgramNotActivatedError())
	}

	requireNotPermitted := func(caller common.Address) {
		t.Helper()
		err := arbWasm.DeactivateCodehash(testContext(caller, evm), evm, codehash)
		requireSameError(t, err, arbWasm.ProgramDeactivationNotPermittedError(caller))
	}
	requireNotPermitted(stranger)
	Require(t, arbOwner.RemoveWasmDeactivator(testContext(owner, evm), evm, deactivator))
	requireNotPermitted(deactivator)
}
