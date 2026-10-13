// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package melstandin is the recorder side of nitro-reth's MEL exit-early
// replay. TEMPORARY (NIT-5968): delete it together with
// nitro-reth/bin/arb-replay/src/exit_early.rs once the real MEL driver lands.
//
//	served target block hash = keccak256(targetBlockHash ‖ keccak256(endGlobalState))   // 64-byte stand-in payload
//	endGlobalState           = blockHash ‖ sendRoot ‖ batch ‖ posInBatch                // 32 + 32 + 8 + 8 bytes
package melstandin

import (
	"encoding/binary"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/validator"
)

// PayloadLen is the length of a serialized Payload.
const PayloadLen = 64

// Payload is the preimage of the hash served as the target block hash.
type Payload struct {
	TargetBlockHash    common.Hash
	EndGlobalStateHash common.Hash
}

func (p Payload) Bytes() []byte {
	return append(p.TargetBlockHash.Bytes(), p.EndGlobalStateHash.Bytes()...)
}

// ParsePayload is the inverse of Payload.Bytes.
func ParsePayload(b []byte) (Payload, error) {
	if len(b) != PayloadLen {
		return Payload{}, fmt.Errorf("stand-in payload is %d bytes, want %d", len(b), PayloadLen)
	}
	return Payload{
		TargetBlockHash:    common.BytesToHash(b[:32]),
		EndGlobalStateHash: common.BytesToHash(b[32:]),
	}, nil
}

// Served is what the recorder adds to a validation entry so replay can reach
// the end global state.
type Served struct {
	// PayloadHash is served to replay as the target block hash.
	PayloadHash common.Hash
	// Preimages go into the entry's Keccak256 preimage map: the payload and
	// the end global state, each under its hash.
	Preimages map[common.Hash][]byte
}

// Serve piggybacks end on targetBlockHash.
func Serve(targetBlockHash common.Hash, end validator.GoGlobalState) Served {
	endGlobalState := EndGlobalStateBytes(end)
	endGlobalStateHash := crypto.Keccak256Hash(endGlobalState)
	payload := Payload{TargetBlockHash: targetBlockHash, EndGlobalStateHash: endGlobalStateHash}.Bytes()
	payloadHash := crypto.Keccak256Hash(payload)
	return Served{
		PayloadHash: payloadHash,
		Preimages: map[common.Hash][]byte{
			payloadHash:        payload,
			endGlobalStateHash: endGlobalState,
		},
	}
}

// EndGlobalStateBytes serializes end as the 80-byte end global state, u64s big-endian.
func EndGlobalStateBytes(end validator.GoGlobalState) []byte {
	out := make([]byte, 0, 80)
	out = append(out, end.BlockHash.Bytes()...)
	out = append(out, end.SendRoot.Bytes()...)
	out = binary.BigEndian.AppendUint64(out, end.Batch)
	out = binary.BigEndian.AppendUint64(out, end.PosInBatch)
	return out
}
