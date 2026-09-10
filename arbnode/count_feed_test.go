// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbnode

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/arbnode/mel"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
)

func requireSignal(t *testing.T, ch <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-ch:
	default:
		Fail(t, name, "was not signalled")
	}
}

func requireNoSignal(t *testing.T, ch <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-ch:
		Fail(t, name, "was signalled")
	default:
	}
}

func drain(chans ...<-chan struct{}) {
	for _, ch := range chans {
		select {
		case <-ch:
		default:
		}
	}
}

func TestCountFeedNotifiesEverySubscriber(t *testing.T) {
	var feed countFeed

	first, unsubscribeFirst := feed.subscribe()
	second, unsubscribeSecond := feed.subscribe()
	defer unsubscribeSecond()

	feed.notify()
	requireSignal(t, first, "first subscriber")
	requireSignal(t, second, "second subscriber")

	unsubscribeFirst()
	feed.notify()
	requireNoSignal(t, first, "unsubscribed subscriber")
	requireSignal(t, second, "second subscriber")
}

func TestCountFeedDoesNotBlockOnAnIdleSubscriber(t *testing.T) {
	var feed countFeed

	idle, unsubscribeIdle := feed.subscribe()
	defer unsubscribeIdle()
	active, unsubscribeActive := feed.subscribe()
	defer unsubscribeActive()

	notified := make(chan struct{})
	go func() {
		defer close(notified)
		for range 3 {
			feed.notify()
		}
	}()
	select {
	case <-notified:
	case <-time.After(5 * time.Second):
		Fail(t, "notify blocked on a subscriber that never receives")
	}

	requireSignal(t, idle, "idle subscriber")
	requireNoSignal(t, idle, "idle subscriber")
	requireSignal(t, active, "active subscriber")
}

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

	drain(messages, batches, delayed)
	Require(t, tracker.AddDelayedMessages([]*mel.DelayedInboxMessage{initMsgDelayed, userDelayed}))
	requireSignal(t, delayed, "delayed count on AddDelayedMessages")
	requireNoSignal(t, batches, "batch count on a delayed add that reorgs no batch")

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

	drain(messages, batches, delayed)
	Require(t, tracker.AddSequencerBatches(ctx, nil, []*mel.SequencerInboxBatch{initMsgBatch, userMsgBatch}))
	requireSignal(t, batches, "batch count on AddSequencerBatches")
	requireSignal(t, messages, "message count on AddSequencerBatches")

	// Re-adding userDelayed with a later timestamp reorgs the delayed messages
	// and cascades into the batch that sequenced them.
	userDelayedModified := endOfBlockDelayedMessage(initMsgDelayed.AfterInboxAcc(), 1)

	drain(messages, batches, delayed)
	Require(t, tracker.AddDelayedMessages([]*mel.DelayedInboxMessage{userDelayedModified}))
	requireSignal(t, delayed, "delayed count on a cascading delayed reorg")
	requireSignal(t, batches, "batch count on a cascading delayed reorg")
	requireSignal(t, messages, "message count on a cascading delayed reorg")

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

	drain(messages, batches, delayed)
	Require(t, tracker.ReorgBatchesTo(1))
	requireSignal(t, batches, "batch count on ReorgBatchesTo")
	requireSignal(t, messages, "message count on ReorgBatchesTo")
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
