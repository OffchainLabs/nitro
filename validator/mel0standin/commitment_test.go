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
	fixtureEnd = validator.GoGlobalState{
		BlockHash:  common.HexToHash("0x7171717171717171717171717171717171717171717171717171717171717171"),
		SendRoot:   common.HexToHash("0x7272727272727272727272727272727272727272727272727272727272727272"),
		Batch:      0x7373,
		PosInBatch: 0x74,
	}
	fixtureTargetBlockHash = common.HexToHash("0xa1a3abb52b93053c4c76c8be100d25fc4c4226d76035743b5bbd9b04af4ade4c")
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
	c := Commit(fixtureEnd)
	if c.TargetBlockHash != fixtureTargetBlockHash {
		t.Fatalf("target block hash = %v, want %v", c.TargetBlockHash, fixtureTargetBlockHash)
	}
	if len(c.Preimages) != 1 {
		t.Fatalf("got %d preimages, want 1", len(c.Preimages))
	}
	afterGS := c.Preimages[fixtureTargetBlockHash]
	if !bytes.Equal(afterGS, AfterGSBytes(fixtureEnd)) {
		t.Fatalf("afterGS preimage = %x, want %x", afterGS, AfterGSBytes(fixtureEnd))
	}
	if crypto.Keccak256Hash(afterGS) != fixtureTargetBlockHash {
		t.Fatal("target block hash is not the keccak of afterGS")
	}
}
