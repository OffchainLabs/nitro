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
	"github.com/offchainlabs/nitro/util/testhelpers"
	"github.com/offchainlabs/nitro/validator"
	"github.com/offchainlabs/nitro/validator/mel0standin"
)

// TEMPORARY (NIT-5968): runs nitro-reth's MEL0 replay, which exits early to the
// piggybacked end state, under the arbitrator against the Go recorder's
// commitment. Skips unless the wasm from `make build-mel0-machine` is present.
func TestMel0StandInReplaysTheCommittedEndState(t *testing.T) {
	_, filename, _, _ := runtime.Caller(0)
	machines := path.Join(path.Dir(filename), "../../target/machines")
	wasm := path.Join(machines, "mel0/replay.wasm")
	if _, err := os.Stat(wasm); err != nil {
		t.Skipf("%s missing; run `make build-mel0-machine`", wasm)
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
	commitment := mel0standin.Commit(targetBlockHash, end)

	load := func(input common.Hash, preimages map[common.Hash][]byte) *ArbitratorMachine {
		machine, err := LoadSimpleMachine(wasm, libs, true)
		testhelpers.RequireImpl(t, err)
		t.Cleanup(machine.Destroy)
		testhelpers.RequireImpl(t, machine.SetEndParentChainBlockHash(input))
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

	machine := load(commitment.Input, commitment.Preimages)
	run(machine)
	if machine.IsErrored() {
		t.Fatal("machine errored on the committed preimage")
	}
	if got := machine.GetGlobalState(); got != end {
		t.Fatalf("end state %v, want %v", got, end)
	}

	// A genuine preimage of the wrong shape: the host serves a 79-byte afterGS
	// because it hashes right (the FFI resolver aborts on anything that does
	// not), and the guest must trap on it before writing anything.
	short := mel0standin.AfterGSBytes(end)[:79]
	shortHash := crypto.Keccak256Hash(short)
	shortCommitment := append(targetBlockHash.Bytes(), shortHash.Bytes()...)
	shortInput := crypto.Keccak256Hash(shortCommitment)
	trapped := load(shortInput, map[common.Hash][]byte{shortInput: shortCommitment, shortHash: short})
	run(trapped)
	if !trapped.IsErrored() {
		t.Fatal("a malformed afterGS validated")
	}
	if got := trapped.GetGlobalState(); got != (validator.GoGlobalState{}) {
		t.Fatalf("a malformed afterGS wrote %v", got)
	}
}
