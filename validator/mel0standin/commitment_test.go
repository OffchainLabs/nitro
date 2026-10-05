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
// must agree byte for byte, so the hash is pinned, not recomputed.
var (
	fixtureTargetBlockHash = common.HexToHash("0x7070707070707070707070707070707070707070707070707070707070707070")
	fixtureEnd             = validator.GoGlobalState{
		BlockHash:  common.HexToHash("0x7171717171717171717171717171717171717171717171717171717171717171"),
		SendRoot:   common.HexToHash("0x7272727272727272727272727272727272727272727272727272727272727272"),
		Batch:      0x7373,
		PosInBatch: 0x74,
	}
	fixtureInput = common.HexToHash("0x1b2069217d5ca21173b53aca718f5b64e445bc6810b62d13e1b8b981b61ed95d")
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
	c := Commit(fixtureTargetBlockHash, fixtureEnd)
	if c.Input != fixtureInput {
		t.Fatalf("input = %v, want %v", c.Input, fixtureInput)
	}
	if len(c.Preimages) != 2 {
		t.Fatalf("got %d preimages, want 2", len(c.Preimages))
	}
	afterGS := AfterGSBytes(fixtureEnd)
	afterGSHash := crypto.Keccak256Hash(afterGS)
	commitment := append(fixtureTargetBlockHash.Bytes(), afterGSHash.Bytes()...)
	if !bytes.Equal(c.Preimages[fixtureInput], commitment) {
		t.Fatalf("commitment preimage = %x, want %x", c.Preimages[fixtureInput], commitment)
	}
	if !bytes.Equal(c.Preimages[afterGSHash], afterGS) {
		t.Fatalf("afterGS preimage = %x, want %x", c.Preimages[afterGSHash], afterGS)
	}
}
