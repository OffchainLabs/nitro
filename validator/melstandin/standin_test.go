// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package melstandin

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/validator"
)

// The guest's fixture (nitro-reth arb-replay `exit_early` tests). Both sides
// must agree byte for byte, so the hash is pinned, not recomputed.
var (
	fixtureTargetBlockHash = common.HexToHash("0x7070707070707070707070707070707070707070707070707070707070707070")
	fixtureEnd             = validator.GoGlobalState{
		BlockHash:  common.HexToHash("0x7171717171717171717171717171717171717171717171717171717171717171"),
		SendRoot:   common.HexToHash("0x7272727272727272727272727272727272727272727272727272727272727272"),
		Batch:      0x7373,
		PosInBatch: 0x74,
	}
	fixturePayloadHash = common.HexToHash("0x1b2069217d5ca21173b53aca718f5b64e445bc6810b62d13e1b8b981b61ed95d")
)

func TestEndGlobalStateBytesFollowTheGlobalStateLayout(t *testing.T) {
	got := EndGlobalStateBytes(fixtureEnd)
	want := bytes.Repeat([]byte{0x71}, 32)
	want = append(want, bytes.Repeat([]byte{0x72}, 32)...)
	want = append(want, 0, 0, 0, 0, 0, 0, 0x73, 0x73)
	want = append(want, 0, 0, 0, 0, 0, 0, 0, 0x74)
	if !bytes.Equal(got, want) {
		t.Fatalf("end global state = %x, want %x", got, want)
	}
}

func TestPayloadBytesAreTheTwoHashesInOrder(t *testing.T) {
	payload := Payload{
		TargetParentChainBlockHash: fixtureTargetBlockHash,
		EndGlobalStateHash:         crypto.Keccak256Hash(EndGlobalStateBytes(fixtureEnd)),
	}
	got := payload.Bytes()
	want := append(fixtureTargetBlockHash.Bytes(), payload.EndGlobalStateHash.Bytes()...)
	if !bytes.Equal(got, want) {
		t.Fatalf("payload = %x, want %x", got, want)
	}
	if len(got) != PayloadLen {
		t.Fatalf("payload is %d bytes, want %d", len(got), PayloadLen)
	}
}

func TestInjectEndStateMatchesTheGuestFixture(t *testing.T) {
	recorded := common.HexToHash("0x4444444444444444444444444444444444444444444444444444444444444444")
	targetBlockHash := fixtureTargetBlockHash
	preimages := daprovider.PreimagesMap{arbutil.Keccak256PreimageType: {recorded: []byte("recorded")}}

	InjectEndState(&targetBlockHash, preimages, fixtureEnd)

	if targetBlockHash != fixturePayloadHash {
		t.Fatalf("target block hash = %v, want %v", targetBlockHash, fixturePayloadHash)
	}
	keccak := preimages[arbutil.Keccak256PreimageType]
	if len(preimages) != 1 || len(keccak) != 3 {
		t.Fatalf("got %v, want the recorded preimage plus two keccak256 ones", preimages)
	}
	if !bytes.Equal(keccak[recorded], []byte("recorded")) {
		t.Fatal("the recorded preimage was lost")
	}
	endGlobalState := EndGlobalStateBytes(fixtureEnd)
	endGlobalStateHash := crypto.Keccak256Hash(endGlobalState)
	payload := append(fixtureTargetBlockHash.Bytes(), endGlobalStateHash.Bytes()...)
	if !bytes.Equal(keccak[fixturePayloadHash], payload) {
		t.Fatalf("payload preimage = %x, want %x", keccak[fixturePayloadHash], payload)
	}
	if !bytes.Equal(keccak[endGlobalStateHash], endGlobalState) {
		t.Fatalf("end global state preimage = %x, want %x", keccak[endGlobalStateHash], endGlobalState)
	}
}
