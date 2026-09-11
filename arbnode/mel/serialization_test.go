// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package mel

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
)

// These tests pin down the serialization contract the JSON-RPC layer relies on
// (arbnode/mel/rpc_runner): the exported fields of the shared inbox types survive a
// JSON round-trip.

func testDelayedMessage() *DelayedInboxMessage {
	reqID := common.Hash{}
	return &DelayedInboxMessage{
		Message: &arbostypes.L1IncomingMessage{
			Header: &arbostypes.L1IncomingMessageHeader{
				Kind:      arbostypes.L1MessageType_EndOfBlock,
				RequestId: &reqID,
				L1BaseFee: common.Big0,
			},
			L2msg: []byte("delayed-msg-0"),
		},
	}
}

func TestDelayedInboxMessageJSONRoundTrip(t *testing.T) {
	t.Parallel()
	msg := testDelayedMessage()
	msg.BlockHash = common.HexToHash("0xabc")
	msg.BeforeInboxAcc = common.HexToHash("0xdef")
	msg.ParentChainBlockNumber = 777

	data, err := json.Marshal(msg)
	require.NoError(t, err)

	var decoded DelayedInboxMessage
	require.NoError(t, json.Unmarshal(data, &decoded))

	require.Equal(t, msg.Hash(), decoded.Hash())
	require.Equal(t, msg.AfterInboxAcc(), decoded.AfterInboxAcc())
}

func TestBatchMetadataJSONRoundTrip(t *testing.T) {
	t.Parallel()
	bm := BatchMetadata{
		Accumulator:         common.HexToHash("0x99"),
		MessageCount:        12345,
		DelayedMessageCount: 42,
		ParentChainBlock:    9000,
	}
	data, err := json.Marshal(bm)
	require.NoError(t, err)
	var decoded BatchMetadata
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, bm, decoded)
}
