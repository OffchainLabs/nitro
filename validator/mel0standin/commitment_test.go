// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package mel0standin

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/validator"
)

// The guest's fixture (nitro-reth arb-replay `exit_early` tests). Both sides
// must agree byte for byte, so the hashes are pinned, not recomputed.
var (
	fixtureAddress = common.HexToAddress("0x7070707070707070707070707070707070707070")
	fixtureEnd     = validator.GoGlobalState{
		BlockHash:  common.HexToHash("0x7171717171717171717171717171717171717171717171717171717171717171"),
		SendRoot:   common.HexToHash("0x7272727272727272727272727272727272727272727272727272727272727272"),
		Batch:      0x7373,
		PosInBatch: 0x74,
	}
	fixtureAfterGSHash = common.HexToHash("0xa1a3abb52b93053c4c76c8be100d25fc4c4226d76035743b5bbd9b04af4ade4c")
	fixtureInput       = common.HexToHash("0xd7be4c737e6861c209aaaf458a2921a14a5777928d7325a9e92b71b62950328f")
)

func TestAfterGSBytesFollowTheGlobalStateLayout(t *testing.T) {
	got := AfterGSBytes(fixtureEnd)
	want := bytes.Repeat([]byte{0x71}, 32)
	want = append(want, bytes.Repeat([]byte{0x72}, 32)...)
	want = append(want, 0, 0, 0, 0, 0, 0, 0x73, 0x73)
	want = append(want, 0, 0, 0, 0, 0, 0, 0, 0x74)
	if !bytes.Equal(got, want) {
		t.Fatalf("afterGS = %x, want %x", got, want)
	}
}

func TestCommitMatchesTheGuestFixture(t *testing.T) {
	c := Commit(fixtureAddress, fixtureEnd)
	if c.Input != fixtureInput {
		t.Fatalf("input = %v, want %v", c.Input, fixtureInput)
	}
	if len(c.Preimages) != 2 {
		t.Fatalf("got %d preimages, want 2", len(c.Preimages))
	}

	commitment := c.Preimages[fixtureInput]
	if len(commitment) != 64 {
		t.Fatalf("commitment is %d bytes, want 64", len(commitment))
	}
	if !bytes.Equal(commitment[:12], make([]byte, 12)) {
		t.Fatalf("address word is not left-padded: %x", commitment[:32])
	}
	if !bytes.Equal(commitment[12:32], fixtureAddress.Bytes()) {
		t.Fatalf("address word carries %x, want %v", commitment[12:32], fixtureAddress)
	}
	if !bytes.Equal(commitment[32:], fixtureAfterGSHash.Bytes()) {
		t.Fatalf("commitment carries afterGS hash %x, want %v", commitment[32:], fixtureAfterGSHash)
	}
	if crypto.Keccak256Hash(commitment) != fixtureInput {
		t.Fatal("input is not the keccak of the commitment")
	}

	afterGS := c.Preimages[fixtureAfterGSHash]
	if !bytes.Equal(afterGS, AfterGSBytes(fixtureEnd)) {
		t.Fatalf("afterGS preimage = %x, want %x", afterGS, AfterGSBytes(fixtureEnd))
	}
	if crypto.Keccak256Hash(afterGS) != fixtureAfterGSHash {
		t.Fatal("afterGS hash is not the keccak of afterGS")
	}
}
