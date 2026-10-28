// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package server_arb

import (
	"bytes"
	"maps"
	"math/big"
	"slices"
	"testing"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/offchainlabs/nitro/util/testhelpers"
)

// melTargetBlock is a helper only: mel_standin_test.go uses it today, and the real MEL driver's
// tests reuse it once the stand-in is gone (NIT-5968).
func melTargetBlock(t *testing.T, config common.Address, batchCount uint64) (common.Hash, map[common.Hash][]byte) {
	t.Helper()
	preimages := map[common.Hash][]byte{}
	build := func(leaves map[common.Hash][]byte) common.Hash {
		st := trie.NewStackTrie(func(_ []byte, hash common.Hash, blob []byte) {
			preimages[hash] = common.CopyBytes(blob)
		})
		for _, key := range slices.SortedFunc(maps.Keys(leaves), func(a, b common.Hash) int { return bytes.Compare(a[:], b[:]) }) {
			testhelpers.RequireImpl(t, st.Update(key[:], leaves[key]))
		}
		return st.Hash()
	}
	storage := func(slot uint64, value common.Hash) map[common.Hash][]byte {
		encoded, err := rlp.EncodeToBytes(common.TrimLeftZeroes(value[:]))
		testhelpers.RequireImpl(t, err)
		return map[common.Hash][]byte{crypto.Keccak256Hash(common.BigToHash(new(big.Int).SetUint64(slot)).Bytes()): encoded}
	}
	account := func(root common.Hash, code []byte) []byte {
		encoded, err := rlp.EncodeToBytes(&types.StateAccount{Nonce: 1, Balance: uint256.NewInt(0), Root: root, CodeHash: crypto.Keccak256(code)})
		testhelpers.RequireImpl(t, err)
		return encoded
	}

	bridge := common.HexToAddress("0xb0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0")
	// MelConfig slot 1 is the Bridge; Bridge slot 7 is sequencerInboxAccs.length.
	configRoot := build(storage(1, common.BytesToHash(bridge.Bytes())))
	bridgeRoot := build(storage(7, common.BigToHash(new(big.Int).SetUint64(batchCount))))
	stateRoot := build(map[common.Hash][]byte{
		crypto.Keccak256Hash(config.Bytes()): account(configRoot, nil),
		crypto.Keccak256Hash(bridge.Bytes()): account(bridgeRoot, []byte("bridge code")),
	})

	header := &types.Header{Number: big.NewInt(42), Root: stateRoot, Difficulty: big.NewInt(0)}
	encoded, err := rlp.EncodeToBytes(header)
	testhelpers.RequireImpl(t, err)
	preimages[header.Hash()] = encoded
	return header.Hash(), preimages
}
