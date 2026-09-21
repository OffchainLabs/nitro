// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package server_arb

import (
	"context"
	"path"
	"reflect"
	"runtime"
	"sort"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/util/testhelpers"
	"github.com/offchainlabs/nitro/validator"
)

func TestEntriesAreDeletedFromPreimageResolversGlobalMap(t *testing.T) {
	resolver := func(arbutil.PreimageType, common.Hash) ([]byte, error) {
		return nil, nil
	}

	sortedKeys := func() []int64 {
		keys := preimageResolvers.Keys()
		sort.Slice(keys, func(i, j int) bool {
			return keys[i] < keys[j]
		})
		return keys
	}

	// clear global map before running test
	preimageKeys := sortedKeys()
	for _, key := range preimageKeys {
		preimageResolvers.Delete(key)
	}

	_, filename, _, _ := runtime.Caller(0)
	wasmDir := path.Join(path.Dir(filename), "../../crates/prover/test-cases/")
	wasmPath := path.Join(wasmDir, "global-state.wasm")
	modulePaths := []string{path.Join(wasmDir, "global-state-wrapper.wasm")}

	machine1, err := LoadSimpleMachine(wasmPath, modulePaths, true)
	testhelpers.RequireImpl(t, err)
	err = machine1.SetPreimageResolver(resolver)
	testhelpers.RequireImpl(t, err)

	machine2, err := LoadSimpleMachine(wasmPath, modulePaths, true)
	testhelpers.RequireImpl(t, err)
	err = machine2.SetPreimageResolver(resolver)
	testhelpers.RequireImpl(t, err)

	machine1Clone1 := machine1.Clone()
	machine1Clone2 := machine1.Clone()

	checkKeys := func(expectedKeys []int64, scenario string) {
		keys := sortedKeys()
		if !reflect.DeepEqual(keys, expectedKeys) {
			t.Fatal("Unexpected preimageResolversKeys got", keys, "expected", expectedKeys, "scenario", scenario)
		}
	}

	machine1ContextId := *machine1.contextId
	machine2ContextId := *machine2.contextId

	checkKeys([]int64{machine1ContextId, machine2ContextId}, "initial")

	// the machine's contextId should change when setting preimage resolver for the second time,
	// and the entry for the old context id should be deleted
	err = machine2.SetPreimageResolver(resolver)
	testhelpers.RequireImpl(t, err)
	if machine2ContextId == *machine2.contextId {
		t.Fatal("Context id didn't change after setting preimage resolver for the second time")
	}
	machine2ContextId = *machine2.contextId
	checkKeys([]int64{machine1ContextId, machine2ContextId}, "after setting preimage resolver for machine2 for the second time")

	machine1Clone1.Destroy()
	checkKeys([]int64{machine1ContextId, machine2ContextId}, "after machine1Clone1 is destroyed")

	machine1.Destroy()
	checkKeys([]int64{machine1ContextId, machine2ContextId}, "after machine1 is destroyed")

	// it is possible to destroy the same machine multiple times
	machine1.Destroy()
	checkKeys([]int64{machine1ContextId, machine2ContextId}, "after machine1 is destroyed again")

	// entry for machine1ContextId should be deleted only after machine1 and all its clones are destroyed
	machine1Clone2.Destroy()
	checkKeys([]int64{machine2ContextId}, "after machine1Clone2 is destroyed")

	machine2.Destroy()
	checkKeys([]int64{}, "after machine2 is destroyed")
}

func TestSetMelConfigAddressRejectsFrozenMachine(t *testing.T) {
	_, filename, _, _ := runtime.Caller(0)
	wasmDir := path.Join(path.Dir(filename), "../../crates/prover/test-cases/")
	wasmPath := path.Join(wasmDir, "global-state.wasm")
	modulePaths := []string{path.Join(wasmDir, "global-state-wrapper.wasm")}

	machine, err := LoadSimpleMachine(wasmPath, modulePaths, true)
	testhelpers.RequireImpl(t, err)
	defer machine.Destroy()

	if got := machine.GetMelConfigAddress(); got != (common.Address{}) {
		t.Fatalf("fresh machine must report a zero MEL config address, got %v", got)
	}
	address := common.HexToAddress("0x579154ab07094bb990478a43b2e47967e3f749ee")
	if err := machine.SetMelConfigAddress(address); err != nil {
		t.Fatalf("SetMelConfigAddress on a live machine must succeed, got %v", err)
	}
	if got := machine.GetMelConfigAddress(); got != address {
		t.Fatalf("GetMelConfigAddress returned %v, want %v", got, address)
	}
	// Setting execution context must not perturb the machine hash.
	before := machine.Hash()
	if err := machine.SetMelConfigAddress(common.HexToAddress("0x01")); err != nil {
		t.Fatal(err)
	}
	if after := machine.Hash(); after != before {
		t.Fatalf("SetMelConfigAddress changed the machine hash: %v -> %v", before, after)
	}

	machine.Freeze()
	if err := machine.SetMelConfigAddress(address); err == nil || err.Error() != "machine frozen" {
		t.Fatalf("SetMelConfigAddress on a frozen machine must fail with \"machine frozen\", got %v", err)
	}

	// Clones of a frozen machine are not frozen and must accept the setter.
	clone := machine.Clone()
	defer clone.Destroy()
	if err := clone.SetMelConfigAddress(address); err != nil {
		t.Fatalf("SetMelConfigAddress on a clone of a frozen machine must succeed, got %v", err)
	}
}

func TestCloneCarriesMelConfigAddress(t *testing.T) {
	_, filename, _, _ := runtime.Caller(0)
	wasmDir := path.Join(path.Dir(filename), "../../crates/prover/test-cases/")
	wasmPath := path.Join(wasmDir, "global-state.wasm")
	modulePaths := []string{path.Join(wasmDir, "global-state-wrapper.wasm")}

	original, err := LoadSimpleMachine(wasmPath, modulePaths, true)
	testhelpers.RequireImpl(t, err)
	defer original.Destroy()

	address := common.HexToAddress("0x579154ab07094bb990478a43b2e47967e3f749ee")
	testhelpers.RequireImpl(t, original.SetMelConfigAddress(address))

	clone := original.Clone()
	defer clone.Destroy()
	if got := clone.GetMelConfigAddress(); got != address {
		t.Fatalf("clone must carry the MEL config address: got %v, want %v", got, address)
	}
	if clone.Hash() != original.Hash() {
		t.Fatal("clone must have the same machine hash as the original")
	}

	// The clone owns its copy: changing either side must not leak to the other.
	other := common.HexToAddress("0x01")
	testhelpers.RequireImpl(t, original.SetMelConfigAddress(other))
	if got := clone.GetMelConfigAddress(); got != address {
		t.Fatalf("setting the original changed the clone: got %v", got)
	}
	testhelpers.RequireImpl(t, clone.SetMelConfigAddress(common.Address{}))
	if got := original.GetMelConfigAddress(); got != other {
		t.Fatalf("setting the clone changed the original: got %v", got)
	}
}

func TestErroredMachineHashCommitsToGlobalState(t *testing.T) {
	globalState := validator.GoGlobalState{
		BlockHash:  common.HexToHash("0x1111"),
		SendRoot:   common.HexToHash("0x2222"),
		Batch:      3,
		PosInBatch: 4,
	}

	_, filename, _, _ := runtime.Caller(0)
	wasmPath := path.Join(path.Dir(filename), "../../crates/prover/test-cases/errored.wasm")
	machine, err := LoadSimpleMachine(wasmPath, nil, false)
	testhelpers.RequireImpl(t, err)
	defer machine.Destroy()
	testhelpers.RequireImpl(t, machine.SetGlobalState(globalState))

	testhelpers.RequireImpl(t, machine.Step(context.Background(), ^uint64(0)))
	if !machine.IsErrored() {
		t.Fatal("machine did not error, status", machine.Status())
	}

	expected := crypto.Keccak256Hash([]byte("Machine errored:"), globalState.Hash().Bytes())
	if machine.Hash() != expected {
		t.Fatal("got errored machine hash", machine.Hash(), "expected", expected)
	}
}
