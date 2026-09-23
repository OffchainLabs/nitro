// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"bytes"
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
)

// A replay resolving messageHash out of delayedInboxAccs depends on both the fixed 133-byte width
// and the trailing keccak256(messageData).
func TestBridgeMessageHashPreimageLayout(t *testing.T) {
	requestId := common.BigToHash(big.NewInt(3))
	msg := arbostypes.L1IncomingMessage{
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
	preimage, err := msg.BridgeMessageHashPreimage()
	require.NoError(t, err)
	require.Len(t, preimage, 133)
	// Every field at its offset: the adjacent same-width pairs (blockNumber/timestamp,
	// inboxSeqNum/baseFeeL1) are where a transposition would otherwise go unnoticed.
	require.Equal(t, msg.Header.Kind, preimage[0])
	require.Equal(t, msg.Header.Poster.Bytes(), preimage[1:21], "poster is 20 bytes, not left-padded as in Serialize")
	require.Equal(t, msg.Header.BlockNumber, binary.BigEndian.Uint64(preimage[21:29]))
	require.Equal(t, msg.Header.Timestamp, binary.BigEndian.Uint64(preimage[29:37]))
	require.Equal(t, msg.Header.RequestId.Bytes(), preimage[37:69], "inboxSeqNum is the RequestId")
	require.Equal(t, common.BigToHash(msg.Header.L1BaseFee).Bytes(), preimage[69:101])
	require.Equal(t, crypto.Keccak256(msg.L2msg), preimage[101:], "body is replaced by its hash")

	noRequestId := msg
	noRequestId.Header = &arbostypes.L1IncomingMessageHeader{L1BaseFee: big.NewInt(1)}
	_, err = noRequestId.BridgeMessageHashPreimage()
	require.Error(t, err)
}

func TestSerializeAndParseL1Message(t *testing.T) {
	chainId := big.NewInt(6345634)
	requestId := common.BigToHash(big.NewInt(3))
	header := arbostypes.L1IncomingMessageHeader{
		Kind:        arbostypes.L1MessageType_EndOfBlock,
		Poster:      common.BigToAddress(big.NewInt(4684)),
		BlockNumber: 864513,
		Timestamp:   8794561564,
		RequestId:   &requestId,
		L1BaseFee:   big.NewInt(10000000000000),
	}
	msg := arbostypes.L1IncomingMessage{
		Header:             &header,
		L2msg:              []byte{3, 2, 1},
		LegacyBatchGasCost: nil,
		BatchDataStats:     nil,
	}
	serialized, err := msg.Serialize()
	if err != nil {
		t.Error(err)
	}
	newMsg, err := arbostypes.ParseIncomingL1Message(bytes.NewReader(serialized), nil)
	if err != nil {
		t.Error(err)
	}
	txes, buildOnErr, err := ParseL2Transactions(newMsg, chainId, params.MaxDebugArbosVersionSupported)
	if err != nil {
		t.Error(err)
	}
	require.True(t, buildOnErr)
	if len(txes) != 0 {
		Fail(t, "unexpected tx count")
	}
}

func TestParseL2TransactionsErrorClassification(t *testing.T) {
	chainID := big.NewInt(42161)

	tests := []struct {
		name         string
		msg          *arbostypes.L1IncomingMessage
		wantBuildErr bool
	}{
		{
			name: "too large l2 message can advance",
			msg: &arbostypes.L1IncomingMessage{
				Header: &arbostypes.L1IncomingMessageHeader{Kind: arbostypes.L1MessageType_L2Message},
				L2msg:  make([]byte, arbostypes.MaxL2MessageSize+1),
			},
			wantBuildErr: true,
		},
		{
			name: "missing request id for deposit halts",
			msg: &arbostypes.L1IncomingMessage{
				Header: &arbostypes.L1IncomingMessageHeader{Kind: arbostypes.L1MessageType_EthDeposit},
			},
			wantBuildErr: false,
		},
		{
			name: "sequencer message with garbage data can advance",
			msg: &arbostypes.L1IncomingMessage{
				Header: &arbostypes.L1IncomingMessageHeader{Kind: arbostypes.L1MessageType_L2Message},
				L2msg:  []byte{99},
			},
			wantBuildErr: true,
		},
		{
			name: "batch posting report without batchDataStats cannot advance",
			msg: &arbostypes.L1IncomingMessage{
				Header: &arbostypes.L1IncomingMessageHeader{Kind: arbostypes.L1MessageType_BatchPostingReport},
				// 32 timestamp + 20 poster + 32 dataHash + 32 batchNum + 32 l1BaseFee
				L2msg: make([]byte, 32+20+32+32+32),
			},
			wantBuildErr: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, buildOnErr, err := ParseL2Transactions(tc.msg, chainID, params.MaxDebugArbosVersionSupported)
			if err == nil {
				t.Fatal("expected parse error")
			}
			if buildOnErr != tc.wantBuildErr {
				t.Fatalf("unexpected buildOnErr: got %v want %v", buildOnErr, tc.wantBuildErr)
			}
		})
	}
}
