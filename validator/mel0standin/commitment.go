// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package mel0standin is the recorder side of nitro-reth's MEL0 exit-early
// replay. TEMPORARY (NIT-5968): delete it together with
// nitro-reth/bin/arb-replay/src/exit_early.rs once the real MEL0 driver lands.
//
//	served target block hash = keccak256(targetBlockHash ‖ keccak256(afterGS))   // 64-byte preimage
//	afterGS                  = blockHash ‖ sendRoot ‖ batch ‖ posInBatch         // 32 + 32 + 8 + 8 bytes
package mel0standin

import (
	"encoding/binary"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/validator"
)

// Commitment is what the recorder adds to a validation entry so replay can
// reach the committed end state.
type Commitment struct {
	// Input is served to replay as the target block hash.
	Input common.Hash
	// Preimages go into the entry's Keccak256 preimage map.
	Preimages map[common.Hash][]byte
}

// Commit piggybacks end on targetBlockHash.
func Commit(targetBlockHash common.Hash, end validator.GoGlobalState) Commitment {
	afterGS := AfterGSBytes(end)
	afterGSHash := crypto.Keccak256Hash(afterGS)
	commitment := make([]byte, 0, 64)
	commitment = append(commitment, targetBlockHash.Bytes()...)
	commitment = append(commitment, afterGSHash.Bytes()...)
	input := crypto.Keccak256Hash(commitment)
	return Commitment{
		Input: input,
		Preimages: map[common.Hash][]byte{
			input:       commitment,
			afterGSHash: afterGS,
		},
	}
}

// AfterGSBytes serializes end as the 80-byte afterGS, u64s big-endian.
func AfterGSBytes(end validator.GoGlobalState) []byte {
	out := make([]byte, 0, 80)
	out = append(out, end.BlockHash.Bytes()...)
	out = append(out, end.SendRoot.Bytes()...)
	out = binary.BigEndian.AppendUint64(out, end.Batch)
	out = binary.BigEndian.AppendUint64(out, end.PosInBatch)
	return out
}
