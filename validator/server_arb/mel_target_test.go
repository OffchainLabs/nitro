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
	bridge := common.HexToAddress("0xb0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0")
	// MelConfig slot 1 is the Bridge; Bridge slot 7 is sequencerInboxAccs.length.
	configRoot := recordTrie(t, preimages, storageSlot(t, 1, common.BytesToHash(bridge.Bytes())))
	bridgeRoot := recordTrie(t, preimages, storageSlot(t, 7, common.BigToHash(new(big.Int).SetUint64(batchCount))))
	stateRoot := recordTrie(t, preimages, map[common.Hash][]byte{
		crypto.Keccak256Hash(config.Bytes()): encodeAccount(t, configRoot, nil),
		crypto.Keccak256Hash(bridge.Bytes()): encodeAccount(t, bridgeRoot, []byte("bridge code")),
	})

	header := &types.Header{Number: big.NewInt(42), Root: stateRoot, Difficulty: big.NewInt(0)}
	encoded, err := rlp.EncodeToBytes(header)
	testhelpers.RequireImpl(t, err)
	preimages[header.Hash()] = encoded
	return header.Hash(), preimages
}

// recordTrie builds a trie of leaves keyed by already-hashed keys, adds every node to
// preimages under its hash, and returns the root.
func recordTrie(t *testing.T, preimages map[common.Hash][]byte, leaves map[common.Hash][]byte) common.Hash {
	t.Helper()
	st := trie.NewStackTrie(func(_ []byte, hash common.Hash, blob []byte) {
		preimages[hash] = common.CopyBytes(blob)
	})
	// A stack trie takes its keys in ascending order.
	for _, key := range slices.SortedFunc(maps.Keys(leaves), func(a, b common.Hash) int { return bytes.Compare(a[:], b[:]) }) {
		testhelpers.RequireImpl(t, st.Update(key[:], leaves[key]))
	}
	return st.Hash()
}

func storageSlot(t *testing.T, slot uint64, value common.Hash) map[common.Hash][]byte {
	t.Helper()
	encoded, err := rlp.EncodeToBytes(common.TrimLeftZeroes(value[:]))
	testhelpers.RequireImpl(t, err)
	return map[common.Hash][]byte{crypto.Keccak256Hash(common.BigToHash(new(big.Int).SetUint64(slot)).Bytes()): encoded}
}

func encodeAccount(t *testing.T, storageRoot common.Hash, code []byte) []byte {
	t.Helper()
	encoded, err := rlp.EncodeToBytes(&types.StateAccount{Nonce: 1, Balance: uint256.NewInt(0), Root: storageRoot, CodeHash: crypto.Keccak256(code)})
	testhelpers.RequireImpl(t, err)
	return encoded
}
