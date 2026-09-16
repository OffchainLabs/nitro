// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbnode

import (
	"encoding/binary"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/arbnode/mel"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/util/changefeed/changefeedtest"
)

// TestConsensusCountFeedsFireOnEveryWritePath drives the write paths that
// persist a message, batch or delayed count, and asserts each one signals.
func TestConsensusCountFeedsFireOnEveryWritePath(t *testing.T) {
	ctx := t.Context()

	exec, streamer, db, _ := NewTransactionStreamerForTest(t, ctx, common.Address{})
	tracker, err := NewInboxTracker(db, streamer, nil)
	Require(t, err)

	Require(t, streamer.Start(ctx))
	Require(t, exec.Start(ctx))
	init, err := streamer.GetMessage(0)
	Require(t, err)

	messages, unsubscribeMessages := streamer.SubscribeMessageCount()
	defer unsubscribeMessages()
	batches, unsubscribeBatches := tracker.SubscribeBatchCount()
	defer unsubscribeBatches()
	delayed, unsubscribeDelayed := tracker.SubscribeDelayedCount()
	defer unsubscribeDelayed()

	initMsgDelayed := &mel.DelayedInboxMessage{Message: init.Message}
	userDelayed := endOfBlockDelayedMessage(initMsgDelayed.AfterInboxAcc(), 0)

	changefeedtest.Drain(messages, batches, delayed)
	Require(t, tracker.AddDelayedMessages([]*mel.DelayedInboxMessage{initMsgDelayed, userDelayed}))
	changefeedtest.RequireSignal(t, delayed, "delayed count on AddDelayedMessages")
	changefeedtest.RequireNoSignal(t, batches, "batch count on a delayed add that reorgs no batch")

	initMsgBatch := &mel.SequencerInboxBatch{
		SequenceNumber:    0,
		AfterInboxAcc:     [32]byte{1},
		AfterDelayedAcc:   initMsgDelayed.AfterInboxAcc(),
		AfterDelayedCount: 1,
		Serialized:        serializedBatch(1),
	}
	userMsgBatch := &mel.SequencerInboxBatch{
		SequenceNumber:    1,
		BeforeInboxAcc:    [32]byte{1},
		AfterInboxAcc:     [32]byte{2},
		AfterDelayedAcc:   userDelayed.AfterInboxAcc(),
		AfterDelayedCount: 2,
		Serialized:        serializedBatch(2),
	}

	changefeedtest.Drain(messages, batches, delayed)
	Require(t, tracker.AddSequencerBatches(ctx, nil, []*mel.SequencerInboxBatch{initMsgBatch, userMsgBatch}))
	changefeedtest.RequireSignal(t, batches, "batch count on AddSequencerBatches")
	changefeedtest.RequireSignal(t, messages, "message count on AddSequencerBatches")

	// Re-adding userDelayed with a later timestamp reorgs the delayed messages
	// and cascades into the batch that sequenced them.
	userDelayedModified := endOfBlockDelayedMessage(initMsgDelayed.AfterInboxAcc(), 1)

	changefeedtest.Drain(messages, batches, delayed)
	Require(t, tracker.AddDelayedMessages([]*mel.DelayedInboxMessage{userDelayedModified}))
	changefeedtest.RequireSignal(t, delayed, "delayed count on a cascading delayed reorg")
	changefeedtest.RequireSignal(t, batches, "batch count on a cascading delayed reorg")
	changefeedtest.RequireSignal(t, messages, "message count on a cascading delayed reorg")

	batchCount, err := tracker.GetBatchCount()
	Require(t, err)
	if batchCount != 1 {
		Fail(t, "Unexpected tracker batch count", batchCount, "(expected 1)")
	}

	emptyBatch := &mel.SequencerInboxBatch{
		SequenceNumber:    1,
		BeforeInboxAcc:    [32]byte{1},
		AfterInboxAcc:     [32]byte{2},
		AfterDelayedAcc:   initMsgDelayed.AfterInboxAcc(),
		AfterDelayedCount: 1,
		Serialized:        serializedBatch(1),
	}
	Require(t, tracker.AddSequencerBatches(ctx, nil, []*mel.SequencerInboxBatch{emptyBatch}))

	changefeedtest.Drain(messages, batches, delayed)
	Require(t, tracker.ReorgBatchesTo(1))
	changefeedtest.RequireSignal(t, batches, "batch count on ReorgBatchesTo")
	changefeedtest.RequireSignal(t, messages, "message count on ReorgBatchesTo")
}

// endOfBlockDelayedMessage builds the delayed message at request id 1 that
// follows beforeAcc.
func endOfBlockDelayedMessage(beforeAcc common.Hash, timestamp uint64) *mel.DelayedInboxMessage {
	requestId := common.BigToHash(common.Big1)
	return &mel.DelayedInboxMessage{
		BeforeInboxAcc: beforeAcc,
		Message: &arbostypes.L1IncomingMessage{
			Header: &arbostypes.L1IncomingMessageHeader{
				Kind:      arbostypes.L1MessageType_EndOfBlock,
				Timestamp: timestamp,
				RequestId: &requestId,
				L1BaseFee: common.Big0,
			},
		},
	}
}

// serializedBatch returns a header-only batch that sequences delayed messages
// up to afterDelayedMessages and holds nothing else.
func serializedBatch(afterDelayedMessages uint64) []byte {
	serialized := make([]byte, 40)
	binary.BigEndian.PutUint64(serialized[32:], afterDelayedMessages)
	return serialized
}
