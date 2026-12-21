// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import "github.com/ethereum/go-ethereum/common"

func argsForStorageRead(key common.Hash) []byte {
	return append([]byte{0x00}, key[:]...)
}

func argsForStorageWrite(key, value common.Hash) []byte {
	return append(append([]byte{0x01}, key[:]...), value[:]...)
}
