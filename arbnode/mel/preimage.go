// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package mel

// The byte layouts the Bridge commits to, which a replay resolves by hash. Both the Go recorder
// that fills a preimage map and the replay that walks one read them from here, so the two cannot
// drift: a layout stated twice is a replay that resolves a hash to nothing.

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/util/arbmath"
)

const (
	// MessageHashPreimageLength is the length of Messages.messageHash's preimage: kind 1 +
	// sender 20 + blockNumber 8 + timestamp 8 + inboxSeqNum 32 + baseFeeL1 32 + dataHash 32.
	MessageHashPreimageLength = 133
	// BatchAccPreimageLength is the length of sequencerInboxAccs[n]'s preimage:
	// beforeAcc || dataHash || delayedAcc.
	BatchAccPreimageLength = 3 * common.HashLength
	// DelayedAccPreimageLength is the length of delayedInboxAccs[i]'s preimage:
	// prevAcc || messageHash.
	DelayedAccPreimageLength = 2 * common.HashLength
)

// MessageHashDataHashOffset is where keccak256(L2msg) starts in a messageHash preimage. It is the
// only route from the accumulator chain to a message body.
const MessageHashDataHashOffset = MessageHashPreimageLength - common.HashLength

// MessageHashPreimage returns the preimage of Messages.messageHash, which delayedInboxAccs commits
// to. Unlike L1IncomingMessage.Serialize, the poster is 20 bytes and the body is replaced by
// keccak256(L2msg).
func MessageHashPreimage(msg *arbostypes.L1IncomingMessage) ([]byte, error) {
	if msg.Header.RequestId == nil {
		return nil, fmt.Errorf("cannot hash L1IncomingMessage without RequestId")
	}
	if msg.Header.L1BaseFee == nil {
		return nil, fmt.Errorf("cannot hash L1IncomingMessage without L1BaseFee")
	}
	return messageHashPreimage(msg), nil
}

// messageHashPreimage packs without the nil checks, for AfterInboxAcc, which has no error to
// return and has always assumed a fully populated header.
func messageHashPreimage(msg *arbostypes.L1IncomingMessage) []byte {
	preimage := make([]byte, 0, MessageHashPreimageLength)
	preimage = append(preimage, msg.Header.Kind)
	preimage = append(preimage, msg.Header.Poster.Bytes()...)
	preimage = append(preimage, arbmath.UintToBytes(msg.Header.BlockNumber)...)
	preimage = append(preimage, arbmath.UintToBytes(msg.Header.Timestamp)...)
	// The Bridge's inboxSeqNum is what nitro carries as the RequestId.
	preimage = append(preimage, msg.Header.RequestId.Bytes()...)
	preimage = append(preimage, arbmath.U256Bytes(msg.Header.L1BaseFee)...)
	preimage = append(preimage, crypto.Keccak256(msg.L2msg)...)
	return preimage
}

// BatchAccPreimage returns the preimage of sequencerInboxAccs[n], as AbsBridge accumulates it.
func BatchAccPreimage(beforeAcc, dataHash, delayedAcc common.Hash) []byte {
	preimage := make([]byte, 0, BatchAccPreimageLength)
	preimage = append(preimage, beforeAcc.Bytes()...)
	preimage = append(preimage, dataHash.Bytes()...)
	preimage = append(preimage, delayedAcc.Bytes()...)
	return preimage
}

// SplitBatchAccPreimage is BatchAccPreimage's inverse.
func SplitBatchAccPreimage(preimage []byte) (beforeAcc, dataHash, delayedAcc common.Hash, err error) {
	if len(preimage) != BatchAccPreimageLength {
		return common.Hash{}, common.Hash{}, common.Hash{}, fmt.Errorf(
			"invalid batch accumulator preimage length: %d, wanted %d", len(preimage), BatchAccPreimageLength)
	}
	return common.BytesToHash(preimage[:common.HashLength]),
		common.BytesToHash(preimage[common.HashLength : 2*common.HashLength]),
		common.BytesToHash(preimage[2*common.HashLength:]),
		nil
}

// DelayedAccPreimage returns the preimage of delayedInboxAccs[i], as AbsBridge accumulates it.
func DelayedAccPreimage(prevAcc, msgHash common.Hash) []byte {
	preimage := make([]byte, 0, DelayedAccPreimageLength)
	preimage = append(preimage, prevAcc.Bytes()...)
	preimage = append(preimage, msgHash.Bytes()...)
	return preimage
}

// SplitPreimage is DelayedAccPreimage's inverse: it splits a two-hash preimage into its left
// (previous accumulator) and right (message hash) halves.
func SplitPreimage(preimage []byte) (left, right common.Hash, err error) {
	if len(preimage) != DelayedAccPreimageLength {
		return common.Hash{}, common.Hash{}, fmt.Errorf(
			"invalid preimage length: %d, wanted %d", len(preimage), DelayedAccPreimageLength)
	}
	return common.BytesToHash(preimage[:common.HashLength]), common.BytesToHash(preimage[common.HashLength:]), nil
}
