// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package mel0standin is the recorder side of nitro-reth's TEMPORARY MEL0
// exit-early replay (NIT-5889). DELETE IT together with
// nitro-reth/bin/arb-replay/src/exit_early.rs once the real MEL0 driver lands.
//
// Replay built with `--features mel_0` skips execution and resolves the
// expected end state from the MEL-config-address input:
//
//	melConfigInput   = keccak256(melConfigAddress ‖ keccak256(afterGS))   // 64-byte preimage
//	melConfigAddress = the real config contract address, left-padded to 32 bytes
//	afterGS          = blockHash ‖ sendRoot ‖ batch ‖ posInBatch           // 32 + 32 + 8 + 8 bytes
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
	// Input is served to replay as the MEL config address.
	Input common.Hash
	// Preimages go into the entry's Keccak256 preimage map.
	Preimages map[common.Hash][]byte
}

// Commit folds end into the MEL-config-address slot of melConfigAddress.
func Commit(melConfigAddress common.Address, end validator.GoGlobalState) Commitment {
	afterGS := AfterGSBytes(end)
	afterGSHash := crypto.Keccak256Hash(afterGS)
	addressWord := common.BytesToHash(melConfigAddress.Bytes())
	commitment := append(addressWord.Bytes(), afterGSHash.Bytes()...)
	input := crypto.Keccak256Hash(commitment)
	return Commitment{
		Input: input,
		Preimages: map[common.Hash][]byte{
			input:       commitment,
			afterGSHash: afterGS,
		},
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
