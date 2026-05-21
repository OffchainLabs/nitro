// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
)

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
