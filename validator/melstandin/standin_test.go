// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package melstandin

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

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
		TargetBlockHash:    fixtureTargetBlockHash,
		EndGlobalStateHash: crypto.Keccak256Hash(EndGlobalStateBytes(fixtureEnd)),
	}
	got := payload.Bytes()
	want := append(fixtureTargetBlockHash.Bytes(), payload.EndGlobalStateHash.Bytes()...)
	if !bytes.Equal(got, want) {
		t.Fatalf("payload = %x, want %x", got, want)
	}
	parsed, err := ParsePayload(got)
	if err != nil {
		t.Fatal(err)
	}
	if parsed != payload {
		t.Fatalf("parsed %+v, want %+v", parsed, payload)
	}
	if _, err := ParsePayload(got[:PayloadLen-1]); err == nil {
		t.Fatal("a short payload parsed")
	}
}

func TestServeMatchesTheGuestFixture(t *testing.T) {
	s := Serve(fixtureTargetBlockHash, fixtureEnd)
	if s.PayloadHash != fixturePayloadHash {
		t.Fatalf("payload hash = %v, want %v", s.PayloadHash, fixturePayloadHash)
	}
	if len(s.Preimages) != 2 {
		t.Fatalf("got %d preimages, want 2", len(s.Preimages))
	}
	endGlobalState := EndGlobalStateBytes(fixtureEnd)
	endGlobalStateHash := crypto.Keccak256Hash(endGlobalState)
	payload := append(fixtureTargetBlockHash.Bytes(), endGlobalStateHash.Bytes()...)
	if !bytes.Equal(s.Preimages[fixturePayloadHash], payload) {
		t.Fatalf("payload preimage = %x, want %x", s.Preimages[fixturePayloadHash], payload)
	}
	if !bytes.Equal(s.Preimages[endGlobalStateHash], endGlobalState) {
		t.Fatalf("end global state preimage = %x, want %x", s.Preimages[endGlobalStateHash], endGlobalState)
	}
}
