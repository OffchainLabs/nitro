// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package server_arb

import (
	"context"
	"os"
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

// parent-chain-inputs.wasm copies both inputs into global state and halts, so its final
// machine hash depends on exactly the two values the setters installed.
func TestParentChainInputsReachTheMachineHash(t *testing.T) {
	_, filename, _, _ := runtime.Caller(0)
	wasmDir := path.Join(path.Dir(filename), "../../crates/prover/test-cases/")
	wasmPath := path.Join(wasmDir, "parent-chain-inputs.wasm")
	modulePaths := []string{path.Join(wasmDir, "parent-chain-inputs-wrapper.wasm")}

	blockHash := common.HexToHash("0x8081828384858687888990919293949596979899a0a1a2a3a4a5a6a7a8a9b0b1")
	config := common.HexToAddress("0x579154ab07094bb990478a43b2e47967e3f749ee")

	runToCompletion := func(m *ArbitratorMachine) {
		t.Helper()
		for m.IsRunning() {
			testhelpers.RequireImpl(t, m.Step(context.Background(), 1000))
		}
		if m.IsErrored() {
			t.Fatal("machine errored")
		}
	}

	machine, err := LoadSimpleMachine(wasmPath, modulePaths, true)
	testhelpers.RequireImpl(t, err)
	defer machine.Destroy()
	testhelpers.RequireImpl(t, machine.SetEndParentChainBlockHash(blockHash))
	testhelpers.RequireImpl(t, machine.SetMelConfigAddress(config))

	// Setting the inputs must not change the starting hash.
	untouched, err := LoadSimpleMachine(wasmPath, modulePaths, true)
	testhelpers.RequireImpl(t, err)
	defer untouched.Destroy()
	if machine.Hash() != untouched.Hash() {
		t.Fatal("setting parent-chain inputs changed the starting machine hash")
	}

	// A clone carries the inputs.
	clone := machine.Clone()
	defer clone.Destroy()
	runToCompletion(machine)
	runToCompletion(clone)
	if machine.Hash() != clone.Hash() {
		t.Fatalf("clone diverged: %v vs %v", machine.Hash(), clone.Hash())
	}

	gs := machine.GetGlobalState()
	if gs.BlockHash != blockHash {
		t.Fatalf("slot 0 = %v, want the target block hash %v", gs.BlockHash, blockHash)
	}
	if want := common.BytesToHash(config.Bytes()); gs.SendRoot != want {
		t.Fatalf("slot 1 = %v, want the left-padded config address %v", gs.SendRoot, want)
	}

	// A different config address must end on a different hash.
	other, err := LoadSimpleMachine(wasmPath, modulePaths, true)
	testhelpers.RequireImpl(t, err)
	defer other.Destroy()
	testhelpers.RequireImpl(t, other.SetEndParentChainBlockHash(blockHash))
	testhelpers.RequireImpl(t, other.SetMelConfigAddress(common.HexToAddress("0x01")))
	runToCompletion(other)
	if other.Hash() == machine.Hash() {
		t.Fatal("a different config address produced the same final machine hash")
	}
}

// parent-chain-inputs-wavmio.wasm reads both inputs through the `wavmio` imports the
// real host_io.wasm serves, so the host-io path is covered end to end. Needs the wasm
// libraries from `make build-wasm-libs`; skips otherwise.
func TestParentChainInputsFlowThroughHostIo(t *testing.T) {
	_, filename, _, _ := runtime.Caller(0)
	wasmPath := path.Join(path.Dir(filename), "../../crates/prover/test-cases/parent-chain-inputs-wavmio.wasm")
	var libs []string
	for _, lib := range []string{"wasi_stub", "host_io"} {
		libPath := path.Join(path.Dir(filename), "../../target/machines/latest", lib+".wasm")
		if _, err := os.Stat(libPath); err != nil {
			t.Skipf("%s missing; run `make build-wasm-libs`", libPath)
		}
		libs = append(libs, libPath)
	}

	blockHash := common.HexToHash("0x8081828384858687888990919293949596979899a0a1a2a3a4a5a6a7a8a9b0b1")
	config := common.HexToAddress("0x579154ab07094bb990478a43b2e47967e3f749ee")

	machine, err := LoadSimpleMachine(wasmPath, libs, true)
	testhelpers.RequireImpl(t, err)
	defer machine.Destroy()
	testhelpers.RequireImpl(t, machine.SetEndParentChainBlockHash(blockHash))
	testhelpers.RequireImpl(t, machine.SetMelConfigAddress(config))
	for machine.IsRunning() {
		testhelpers.RequireImpl(t, machine.Step(context.Background(), 1000))
	}
	if machine.IsErrored() {
		t.Fatal("machine errored")
	}

	gs := machine.GetGlobalState()
	if gs.BlockHash != blockHash {
		t.Fatalf("slot 0 = %v, want the target block hash %v", gs.BlockHash, blockHash)
	}
	if want := common.BytesToHash(config.Bytes()); gs.SendRoot != want {
		t.Fatalf("slot 1 = %v, want the left-padded config address %v", gs.SendRoot, want)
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
