// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package mel0standin is the recorder side of nitro-reth's MEL0 exit-early
// replay. TEMPORARY (NIT-5968): delete it together with
// nitro-reth/bin/arb-replay/src/exit_early.rs once the real MEL0 driver lands.
//
//	targetBlockHash = keccak256(afterGS)
//	afterGS         = blockHash ‖ sendRoot ‖ batch ‖ posInBatch   // 32 + 32 + 8 + 8 bytes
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
	// TargetBlockHash is served to replay as the target block hash.
	TargetBlockHash common.Hash
	// Preimages go into the entry's Keccak256 preimage map.
	Preimages map[common.Hash][]byte
}

// Commit serves end as the preimage of the target block hash.
func Commit(end validator.GoGlobalState) Commitment {
	afterGS := AfterGSBytes(end)
	hash := crypto.Keccak256Hash(afterGS)
	return Commitment{
		TargetBlockHash: hash,
		Preimages:       map[common.Hash][]byte{hash: afterGS},
	}
}

// AfterGSBytes serializes end as blockHash ‖ sendRoot ‖ batch ‖ posInBatch,
// u64s big-endian: 80 bytes.
func AfterGSBytes(end validator.GoGlobalState) []byte {
	out := make([]byte, 0, 80)
	out = append(out, end.BlockHash.Bytes()...)
	out = append(out, end.SendRoot.Bytes()...)
	out = binary.BigEndian.AppendUint64(out, end.Batch)
	out = binary.BigEndian.AppendUint64(out, end.PosInBatch)
	return out
}
