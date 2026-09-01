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

// erroredGlobalState is the state the machine has errored at. Its block hash
// and send root must be non-zero, so that a hash committing to it differs from
// one that doesn't.
var erroredGlobalState = validator.GoGlobalState{
	BlockHash:  common.HexToHash("0x1111"),
	SendRoot:   common.HexToHash("0x2222"),
	Batch:      3,
	PosInBatch: 4,
}

// erroredMachine returns a machine that has halted in the Errored status at
// erroredGlobalState. The caller is responsible for destroying it.
func erroredMachine(t *testing.T, setup func(*ArbitratorMachine)) *ArbitratorMachine {
	t.Helper()

	_, filename, _, _ := runtime.Caller(0)
	wasmPath := path.Join(path.Dir(filename), "../../crates/prover/test-cases/errored.wasm")

	machine, err := LoadSimpleMachine(wasmPath, nil, false)
	testhelpers.RequireImpl(t, err)
	testhelpers.RequireImpl(t, machine.SetGlobalState(erroredGlobalState))
	setup(machine)

	testhelpers.RequireImpl(t, machine.Step(context.Background(), ^uint64(0)))
	if !machine.IsErrored() {
		t.Fatal("machine did not error, status", machine.Status())
	}
	return machine
}

// The BOLD contracts commit to the global state in the errored machine hash,
// so the default arbitrator hash must too.
func TestErroredMachineHashCommitsToGlobalState(t *testing.T) {
	machine := erroredMachine(t, func(*ArbitratorMachine) {})
	defer machine.Destroy()

	expected := crypto.Keccak256Hash(
		[]byte("Machine errored:"),
		erroredGlobalState.Hash().Bytes(),
	)
	if machine.Hash() != expected {
		t.Fatal("got errored machine hash", machine.Hash(), "expected", expected)
	}
}

// The pre-BOLD contracts hash an errored machine to a single fixed value.
func TestPreBoldErroredMachineHashOmitsGlobalState(t *testing.T) {
	machine := erroredMachine(t, func(m *ArbitratorMachine) { m.SetPreBold(true) })
	defer machine.Destroy()

	expected := crypto.Keccak256Hash([]byte("Machine errored:"))
	if machine.Hash() != expected {
		t.Fatal("got pre-BOLD errored machine hash", machine.Hash(), "expected", expected)
	}
}

// The spawner config is the only way an operator can ask for pre-BOLD hashing,
// so it has to reach the machines the spawner loads.
func TestSpawnerPreBoldConfige(t *testing.T) {
	config := DefaultArbitratorSpawnerConfig
	config.PreBold = true
	spawner := &ArbitratorSpawner{
		config: func() *ArbitratorSpawnerConfig { return &config },
	}

	machine := erroredMachine(t, func(m *ArbitratorMachine) {
		input := &validator.ValidationInput{StartState: erroredGlobalState}
		testhelpers.RequireImpl(t, spawner.loadEntryToMachine(context.Background(), input, m))
	})
	defer machine.Destroy()

	expected := crypto.Keccak256Hash([]byte("Machine errored:"))
	if machine.Hash() != expected {
		t.Fatal("got errored machine hash", machine.Hash(), "expected pre-BOLD hash", expected)
	}
}
