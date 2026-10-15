// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package melstandin is the recorder side of nitro-reth's MEL exit-early
// replay. TEMPORARY (NIT-5968): delete it together with
// nitro-reth/bin/arb-replay/src/exit_early.rs once the real MEL driver lands.
//
//	served target parent-chain block hash = keccak256(targetParentChainBlockHash ‖ keccak256(endGlobalState))   // 64-byte stand-in payload
//	endGlobalState                        = blockHash ‖ sendRoot ‖ batch ‖ posInBatch                           // 32 + 32 + 8 + 8 bytes
package melstandin

import (
	"encoding/binary"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/validator"
)

// PayloadLen is the length of a serialized Payload.
const PayloadLen = 64

// Payload is the preimage of the hash served as the target parent-chain block hash.
type Payload struct {
	TargetParentChainBlockHash common.Hash
	EndGlobalStateHash         common.Hash
}

func (p Payload) Bytes() []byte {
	return append(p.TargetParentChainBlockHash.Bytes(), p.EndGlobalStateHash.Bytes()...)
}

// InjectEndState replaces *targetParentChainBlockHash with a hash that also commits to end, and
// adds the keccak256 preimages replay needs to unwrap it to preimages. Call it once per entry.
func InjectEndState(targetParentChainBlockHash *common.Hash, preimages daprovider.PreimagesMap, end validator.GoGlobalState) {
	endGlobalState := EndGlobalStateBytes(end)
	endGlobalStateHash := crypto.Keccak256Hash(endGlobalState)
	payload := Payload{TargetParentChainBlockHash: *targetParentChainBlockHash, EndGlobalStateHash: endGlobalStateHash}.Bytes()
	payloadHash := crypto.Keccak256Hash(payload)

	*targetParentChainBlockHash = payloadHash
	validator.CopyPreimagesInto(preimages, daprovider.PreimagesMap{
		arbutil.Keccak256PreimageType: {
			payloadHash:        payload,
			endGlobalStateHash: endGlobalState,
		},
	})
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
