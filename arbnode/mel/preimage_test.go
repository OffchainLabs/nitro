// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package mel

import (
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
)

func testMessage(seqNum uint64) *arbostypes.L1IncomingMessage {
	requestId := common.BigToHash(new(big.Int).SetUint64(seqNum))
	return &arbostypes.L1IncomingMessage{
		Header: &arbostypes.L1IncomingMessageHeader{
			Kind:        arbostypes.L1MessageType_L2Message,
			Poster:      common.BigToAddress(big.NewInt(4684)),
			BlockNumber: 864513,
			Timestamp:   8794561564,
			RequestId:   &requestId,
			L1BaseFee:   big.NewInt(10000000000000),
		},
		L2msg:              []byte{3, 2, 1},
		LegacyBatchGasCost: nil,
		BatchDataStats:     nil,
	}
}

// A replay resolving messageHash out of delayedInboxAccs depends on both the fixed width and the
// trailing keccak256(messageData).
func TestDelayedMessageHashPreimage_Layout(t *testing.T) {
	msg := testMessage(3)
	preimage, err := DelayedMessageHashPreimage(msg)
	require.NoError(t, err)
	require.Len(t, preimage, DelayedMessageHashPreimageLength)
	// Every field at its offset: the adjacent same-width pairs (blockNumber/timestamp,
	// inboxSeqNum/baseFeeL1) are where a transposition would otherwise go unnoticed.
	require.Equal(t, msg.Header.Kind, preimage[0])
	require.Equal(t, msg.Header.Poster.Bytes(), preimage[1:21], "poster is 20 bytes, not left-padded as in Serialize")
	require.Equal(t, msg.Header.BlockNumber, binary.BigEndian.Uint64(preimage[21:29]))
	require.Equal(t, msg.Header.Timestamp, binary.BigEndian.Uint64(preimage[29:37]))
	require.Equal(t, msg.Header.RequestId.Bytes(), preimage[37:69], "inboxSeqNum is the RequestId")
	require.Equal(t, common.BigToHash(msg.Header.L1BaseFee).Bytes(), preimage[69:DelayedMessageHashDataHashOffset])
	require.Equal(t, crypto.Keccak256(msg.L2msg), preimage[DelayedMessageHashDataHashOffset:], "body is replaced by its hash")
}

func TestDelayedMessageHashPreimage_RejectsIncompleteHeader(t *testing.T) {
	noRequestId := testMessage(3)
	noRequestId.Header = &arbostypes.L1IncomingMessageHeader{L1BaseFee: big.NewInt(1)}
	_, err := DelayedMessageHashPreimage(noRequestId)
	require.Error(t, err)

	requestId := common.BigToHash(big.NewInt(1))
	noBaseFee := testMessage(3)
	noBaseFee.Header = &arbostypes.L1IncomingMessageHeader{RequestId: &requestId}
	_, err = DelayedMessageHashPreimage(noBaseFee)
	require.Error(t, err)
}

// Pins the packing to the accumulator math the replay relies on; if they diverge, a replay walking
// delayedInboxAccs resolves the messageHash to nothing.
func TestDelayedMessageHashPreimage_MatchesAccumulator(t *testing.T) {
	msg := testMessage(3)
	beforeAcc := common.HexToHash("0xfeed")
	preimage, err := DelayedMessageHashPreimage(msg)
	require.NoError(t, err)

	delayed := &DelayedInboxMessage{BeforeInboxAcc: beforeAcc, Message: msg}
	got := crypto.Keccak256Hash(DelayedAccPreimage(beforeAcc, crypto.Keccak256Hash(preimage)))
	require.Equal(t, delayed.AfterInboxAcc(), got)
}

func TestDelayedAccPreimage_RoundTrips(t *testing.T) {
	prevAcc := common.HexToHash("0xaaaa")
	msgHash := common.HexToHash("0xbbbb")
	preimage := DelayedAccPreimage(prevAcc, msgHash)
	require.Len(t, preimage, DelayedAccPreimageLength)

	gotPrev, gotMsgHash, err := SplitDelayedAccPreimage(preimage)
	require.NoError(t, err)
	require.Equal(t, prevAcc, gotPrev)
	require.Equal(t, msgHash, gotMsgHash)

	_, _, err = SplitDelayedAccPreimage(preimage[:len(preimage)-1])
	require.Error(t, err, "a short preimage must not split")
}

func TestBatchAccPreimage_RoundTrips(t *testing.T) {
	beforeAcc := common.HexToHash("0xaaaa")
	dataHash := common.HexToHash("0xbbbb")
	delayedAcc := common.HexToHash("0xcccc")
	preimage := BatchAccPreimage(beforeAcc, dataHash, delayedAcc)
	require.Len(t, preimage, BatchAccPreimageLength)

	gotBefore, gotData, gotDelayed, err := SplitBatchAccPreimage(preimage)
	require.NoError(t, err)
	require.Equal(t, beforeAcc, gotBefore)
	require.Equal(t, dataHash, gotData)
	require.Equal(t, delayedAcc, gotDelayed)

	// The delayed form is one hash shorter, so the two must not accept each other's preimages.
	_, _, _, err = SplitBatchAccPreimage(DelayedAccPreimage(beforeAcc, dataHash))
	require.Error(t, err)
}
