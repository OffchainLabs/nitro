// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package server_arb

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path"
	"runtime"
	"slices"
	"testing"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/util/testhelpers"
	"github.com/offchainlabs/nitro/validator"
	"github.com/offchainlabs/nitro/validator/melstandin"
)

// TEMPORARY (NIT-5968): runs nitro-reth's MEL replay, which exits early to the
// piggybacked end global state, under the arbitrator against what the Go
// recorder serves. Skips unless the wasm from `make build-mel-machine` is present.
func TestMelStandInReplaysTheCommittedEndState(t *testing.T) {
	_, filename, _, _ := runtime.Caller(0)
	machines := path.Join(path.Dir(filename), "../../target/machines")
	wasm := path.Join(machines, "mel/replay.wasm")
	if _, err := os.Stat(wasm); err != nil {
		t.Skipf("%s missing; run `make build-mel-machine`", wasm)
	}
	var libs []string
	for _, lib := range []string{"forward", "soft-float", "wasi_stub", "host_io", "user_host", "arbcompress", "arbcrypto", "program_exec"} {
		libs = append(libs, path.Join(machines, "latest", lib+".wasm"))
	}

	end := validator.GoGlobalState{
		BlockHash:  common.HexToHash("0x7171717171717171717171717171717171717171717171717171717171717171"),
		SendRoot:   common.HexToHash("0x7272727272727272727272727272727272727272727272727272727272727272"),
		Batch:      0x7373,
		PosInBatch: 0x74,
	}
	// Replay traps on an unset or zero config address, and the validator's own entries still carry zero.
	melConfig := common.HexToAddress("0xcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcf")
	// The Go recorder does not record this target state yet.
	targetBlockHash, targetState := melTargetBlock(t, melConfig, end.Batch)
	// What the recorder sets on the validation input: the target block hash with the end
	// state injected, and the preimages.
	served := func(target common.Hash, end validator.GoGlobalState) (common.Hash, map[common.Hash][]byte) {
		withEndState := target
		preimages := daprovider.PreimagesMap{}
		melstandin.InjectEndState(&withEndState, preimages, end)
		maps.Copy(preimages[arbutil.Keccak256PreimageType], targetState)
		return withEndState, preimages[arbutil.Keccak256PreimageType]
	}
	withEndState, preimages := served(targetBlockHash, end)

	type input func(*ArbitratorMachine) error
	target := func(hash common.Hash) input {
		return func(m *ArbitratorMachine) error { return m.SetTargetParentChainBlockHash(hash) }
	}
	config := func(address common.Address) input {
		return func(m *ArbitratorMachine) error { return m.SetMelConfigAddress(address) }
	}
	// An input not set is absent: the machine serves all ones for it.
	load := func(preimages map[common.Hash][]byte, inputs ...input) *ArbitratorMachine {
		machine, err := LoadSimpleMachine(wasm, libs, true)
		testhelpers.RequireImpl(t, err)
		t.Cleanup(machine.Destroy)
		for _, set := range inputs {
			testhelpers.RequireImpl(t, set(machine))
		}
		testhelpers.RequireImpl(t, machine.SetPreimageResolver(func(ty arbutil.PreimageType, hash common.Hash) ([]byte, error) {
			if preimage, ok := preimages[hash]; ok && ty == arbutil.Keccak256PreimageType {
				return preimage, nil
			}
			return nil, fmt.Errorf("no preimage of type %v for %v", ty, hash)
		}))
		return machine
	}
	run := func(machine *ArbitratorMachine) {
		for machine.IsRunning() {
			testhelpers.RequireImpl(t, machine.Step(context.Background(), 100_000))
		}
	}

	runTo := func(name string, target common.Hash, end validator.GoGlobalState, status validator.MachineStatus, want validator.GoGlobalState) {
		withEndState, preimages := served(target, end)
		machine := load(preimages, config(melConfig), func(m *ArbitratorMachine) error { return m.SetTargetParentChainBlockHash(withEndState) })
		run(machine)
		if got := validator.MachineStatus(machine.Status()); got != status {
			t.Fatalf("%s: machine status %v, want %v", name, got, status)
		}
		if got := machine.GetGlobalState(); got != want {
			t.Fatalf("%s: end global state %v, want %v", name, got, want)
		}
	}
	shortOfCount := end
	shortOfCount.Batch--
	runTo("short of the batch count", targetBlockHash, shortOfCount, validator.MachineStatusYielded, shortOfCount)
	runTo("past the batch count", targetBlockHash, end, validator.MachineStatusErrored, end)
	atCount := validator.GoGlobalState{BlockHash: end.BlockHash, SendRoot: end.SendRoot, Batch: end.Batch}
	runTo("at the batch count", targetBlockHash, atCount, validator.MachineStatusFinished, atCount)
	genesis := crypto.Keccak256Hash([]byte("genesis"))
	runTo("genesis", genesis, end, validator.MachineStatusFinished, validator.GoGlobalState{})

	// A preimage of the wrong shape, a 79-byte end global state under its own
	// hash: the guest must trap on it before writing anything.
	short := melstandin.EndGlobalStateBytes(end)[:79]
	shortHash := crypto.Keccak256Hash(short)
	shortPayload := melstandin.Payload{TargetParentChainBlockHash: targetBlockHash, EndGlobalStateHash: shortHash}.Bytes()
	shortPayloadHash := crypto.Keccak256Hash(shortPayload)
	trapped := load(map[common.Hash][]byte{shortPayloadHash: shortPayload, shortHash: short}, target(shortPayloadHash), config(melConfig))
	run(trapped)
	if !trapped.IsErrored() {
		t.Fatal("a malformed end global state validated")
	}
	if got := trapped.GetGlobalState(); got != (validator.GoGlobalState{}) {
		t.Fatalf("a malformed end global state wrote %v", got)
	}

	// A parent-chain input the host never set, or a zero config address, must trap
	// before the guest writes anything.
	for _, tc := range []struct {
		name   string
		inputs []input
	}{
		{"absent MEL config address", []input{target(withEndState)}},
		{"zero MEL config address", []input{target(withEndState), config(common.Address{})}},
		{"absent target parent-chain block hash", []input{config(melConfig)}},
	} {
		unset := load(preimages, tc.inputs...)
		run(unset)
		if !unset.IsErrored() {
			t.Fatalf("%s: validated", tc.name)
		}
		if got := unset.GetGlobalState(); got != (validator.GoGlobalState{}) {
			t.Fatalf("%s: wrote %v", tc.name, got)
		}
	}
}

func melTargetBlock(t *testing.T, config common.Address, batchCount uint64) (common.Hash, map[common.Hash][]byte) {
	t.Helper()
	preimages := map[common.Hash][]byte{}
	build := func(leaves map[common.Hash][]byte) common.Hash {
		st := trie.NewStackTrie(func(_ []byte, hash common.Hash, blob []byte) {
			preimages[hash] = common.CopyBytes(blob)
		})
		for _, key := range slices.SortedFunc(maps.Keys(leaves), func(a, b common.Hash) int { return bytes.Compare(a[:], b[:]) }) {
			testhelpers.RequireImpl(t, st.Update(key[:], leaves[key]))
		}
		return st.Hash()
	}
	storage := func(slot uint64, value common.Hash) map[common.Hash][]byte {
		encoded, err := rlp.EncodeToBytes(common.TrimLeftZeroes(value[:]))
		testhelpers.RequireImpl(t, err)
		return map[common.Hash][]byte{crypto.Keccak256Hash(common.BigToHash(new(big.Int).SetUint64(slot)).Bytes()): encoded}
	}
	account := func(root common.Hash, code []byte) []byte {
		encoded, err := rlp.EncodeToBytes(&types.StateAccount{Nonce: 1, Balance: uint256.NewInt(0), Root: root, CodeHash: crypto.Keccak256(code)})
		testhelpers.RequireImpl(t, err)
		return encoded
	}

	bridge := common.HexToAddress("0xb0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0")
	// MelConfig slot 1 is the Bridge; Bridge slot 7 is sequencerInboxAccs.length.
	configRoot := build(storage(1, common.BytesToHash(bridge.Bytes())))
	bridgeRoot := build(storage(7, common.BigToHash(new(big.Int).SetUint64(batchCount))))
	stateRoot := build(map[common.Hash][]byte{
		crypto.Keccak256Hash(config.Bytes()): account(configRoot, nil),
		crypto.Keccak256Hash(bridge.Bytes()): account(bridgeRoot, []byte("bridge code")),
	})

	header := &types.Header{Number: big.NewInt(42), Root: stateRoot, Difficulty: big.NewInt(0)}
	encoded, err := rlp.EncodeToBytes(header)
	testhelpers.RequireImpl(t, err)
	preimages[header.Hash()] = encoded
	return header.Hash(), preimages
}
