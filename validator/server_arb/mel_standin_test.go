// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package server_arb

import (
	"context"
	"fmt"
	"os"
	"path"
	"runtime"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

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
	targetBlockHash := common.HexToHash("0x7070707070707070707070707070707070707070707070707070707070707070")
	// Replay traps on an unset or zero config address, and the validator's own entries still carry zero.
	melConfig := common.HexToAddress("0xcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcf")
	// What the recorder sets on the validation input: the target block hash with the end
	// state injected, and the preimages.
	withEndState := targetBlockHash
	preimages := daprovider.PreimagesMap{}
	melstandin.InjectEndState(&withEndState, preimages, end)

	load := func(targetBlockHash common.Hash, preimages map[common.Hash][]byte) *ArbitratorMachine {
		machine, err := LoadSimpleMachine(wasm, libs, true)
		testhelpers.RequireImpl(t, err)
		t.Cleanup(machine.Destroy)
		testhelpers.RequireImpl(t, machine.SetTargetParentChainBlockHash(targetBlockHash))
		testhelpers.RequireImpl(t, machine.SetMelConfigAddress(melConfig))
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

	machine := load(withEndState, preimages[arbutil.Keccak256PreimageType])
	run(machine)
	if machine.IsErrored() {
		t.Fatal("machine errored on the injected end state")
	}
	if got := machine.GetGlobalState(); got != end {
		t.Fatalf("end global state %v, want %v", got, end)
	}

	// A preimage of the wrong shape, a 79-byte end global state under its own
	// hash: the guest must trap on it before writing anything.
	short := melstandin.EndGlobalStateBytes(end)[:79]
	shortHash := crypto.Keccak256Hash(short)
	shortPayload := melstandin.Payload{TargetParentChainBlockHash: targetBlockHash, EndGlobalStateHash: shortHash}.Bytes()
	shortPayloadHash := crypto.Keccak256Hash(shortPayload)
	trapped := load(shortPayloadHash, map[common.Hash][]byte{shortPayloadHash: shortPayload, shortHash: short})
	run(trapped)
	if !trapped.IsErrored() {
		t.Fatal("a malformed end global state validated")
	}
	if got := trapped.GetGlobalState(); got != (validator.GoGlobalState{}) {
		t.Fatalf("a malformed end global state wrote %v", got)
	}
}
