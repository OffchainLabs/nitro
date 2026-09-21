// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbnode

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/broadcastclient"
	"github.com/offchainlabs/nitro/broadcaster/message"
)

func backfillFeedMessages(first arbutil.MessageIndex, count int) []*message.BroadcastFeedMessage {
	messages := make([]*message.BroadcastFeedMessage, 0, count)
	for i := 0; i < count; i++ {
		msg := arbostypes.EmptyTestMessageWithMetadata
		// Matches the init message, so the delayed count stays monotonic.
		msg.DelayedMessagesRead = 1
		messages = append(messages, &message.BroadcastFeedMessage{
			SequenceNumber: first + arbutil.MessageIndex(i), // #nosec G115
			Message:        msg,
		})
	}
	return messages
}

func messageCount(t *testing.T, streamer *TransactionStreamer) arbutil.MessageIndex {
	t.Helper()
	count, err := streamer.GetMessageCount()
	Require(t, err)
	return count
}

// backfill writes the messages through the backfill path and checks how many it reported written.
func backfill(t *testing.T, streamer *TransactionStreamer, messages []*message.BroadcastFeedMessage, expectWritten int) {
	t.Helper()
	written, err := streamer.AddBroadcastBackfillMessages(messages)
	Require(t, err)
	if written != expectWritten {
		t.Fatalf("backfill reported %v messages written, expected %v", written, expectWritten)
	}
}

func TestAddBroadcastBackfillMessages(t *testing.T) {
	ownerAddress := common.HexToAddress("0x1111111111111111111111111111111111111111")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	exec, streamer, _, _ := NewTransactionStreamerForTest(t, ctx, ownerAddress)
	Require(t, streamer.Start(ctx))
	defer streamer.StopAndWait()
	Require(t, exec.Start(ctx))
	defer exec.StopAndWait()

	// The fake init message is already stored, so the head starts just above it.
	head := messageCount(t, streamer)

	t.Run("contiguous messages are written", func(t *testing.T) {
		backfill(t, streamer, backfillFeedMessages(head, 3), 3)
		if got := messageCount(t, streamer); got != head+3 {
			t.Fatalf("message count is %v, expected %v", got, head+3)
		}
	})

	t.Run("messages already stored are skipped", func(t *testing.T) {
		before := messageCount(t, streamer)
		// Starts below the head, as an aligned chunk usually does, and overlaps it by one.
		backfill(t, streamer, backfillFeedMessages(head, 4), 1)
		if got := messageCount(t, streamer); got != before+1 {
			t.Fatalf("message count is %v, expected %v", got, before+1)
		}
	})

	t.Run("messages beyond the head are ignored", func(t *testing.T) {
		before := messageCount(t, streamer)
		backfill(t, streamer, backfillFeedMessages(before+5, 3), 0)
		if got := messageCount(t, streamer); got != before {
			t.Fatalf("message count is %v, expected it to stay at %v", got, before)
		}
	})

	t.Run("a gap is not required to be contiguous within the batch", func(t *testing.T) {
		messages := backfillFeedMessages(messageCount(t, streamer), 3)
		messages[2].SequenceNumber += 5
		if _, err := streamer.AddBroadcastBackfillMessages(messages); err == nil {
			t.Fatal("expected a non-contiguous batch to be rejected")
		}
	})
}

// TestAddBroadcastBackfillMessagesFlushesQueuedFeed is the case the backfill exists for: live feed
// messages arrive above a gap and wait in the broadcaster queue, and the backfilled messages below
// them must release that queue rather than replace it.
func TestAddBroadcastBackfillMessagesFlushesQueuedFeed(t *testing.T) {
	ownerAddress := common.HexToAddress("0x1111111111111111111111111111111111111111")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	exec, streamer, _, _ := NewTransactionStreamerForTest(t, ctx, ownerAddress)
	Require(t, streamer.Start(ctx))
	defer streamer.StopAndWait()
	Require(t, exec.Start(ctx))
	defer exec.StopAndWait()
	head := messageCount(t, streamer)

	// The live feed is four messages ahead of us, so these cannot be written yet.
	queued := backfillFeedMessages(head+4, 2)
	Require(t, streamer.AddBroadcastMessages(queued))
	if got := messageCount(t, streamer); got != head {
		t.Fatalf("message count is %v, expected the queued feed messages not to be written", got)
	}

	// Backfilling the gap below them should write the gap and release the queue with it. Only the
	// chunk's own messages are reported written.
	backfill(t, streamer, backfillFeedMessages(head, 4), 4)

	expected := head + 6
	if got := messageCount(t, streamer); got != expected {
		t.Fatalf("message count is %v, expected %v: the queued feed messages should have been flushed too", got, expected)
	}
	if pending := streamer.FeedPendingMessageCount(); pending != 0 {
		t.Fatalf("feed pending count is %v, expected the queue to be consumed", pending)
	}
}

// TestAddBroadcastBackfillMessagesPreservesQueueAboveWrite is the shape of a multi-chunk gap: the
// live feed is queued well above the chunk being written, and each write must leave that queue in
// place until one finally reaches it.
func TestAddBroadcastBackfillMessagesPreservesQueueAboveWrite(t *testing.T) {
	ownerAddress := common.HexToAddress("0x1111111111111111111111111111111111111111")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	exec, streamer, _, _ := NewTransactionStreamerForTest(t, ctx, ownerAddress)
	Require(t, streamer.Start(ctx))
	defer streamer.StopAndWait()
	Require(t, exec.Start(ctx))
	defer exec.StopAndWait()
	head := messageCount(t, streamer)

	Require(t, streamer.AddBroadcastMessages(backfillFeedMessages(head+6, 2)))
	queued := head + 8
	if pending := streamer.FeedPendingMessageCount(); pending != queued {
		t.Fatalf("feed pending count is %v, expected %v", pending, queued)
	}

	// The first chunk ends two messages short of the queue.
	backfill(t, streamer, backfillFeedMessages(head, 4), 4)
	if got := messageCount(t, streamer); got != head+4 {
		t.Fatalf("message count is %v, expected %v", got, head+4)
	}
	if pending := streamer.FeedPendingMessageCount(); pending != queued {
		t.Fatalf("feed pending count is %v, expected the queue above the write to stay at %v", pending, queued)
	}

	// The second chunk reaches the queue and releases it.
	backfill(t, streamer, backfillFeedMessages(head+4, 2), 2)
	if got := messageCount(t, streamer); got != queued {
		t.Fatalf("message count is %v, expected %v", got, queued)
	}
	if pending := streamer.FeedPendingMessageCount(); pending != 0 {
		t.Fatalf("feed pending count is %v, expected the queue to be consumed", pending)
	}
}

// TestAddBroadcastBackfillMessagesLiveFeedWinsOverlap pins that where a chunk overlaps the queued
// live feed, the live copies are the ones written: the write stops at the queue and releases it.
func TestAddBroadcastBackfillMessagesLiveFeedWinsOverlap(t *testing.T) {
	ownerAddress := common.HexToAddress("0x1111111111111111111111111111111111111111")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	exec, streamer, _, _ := NewTransactionStreamerForTest(t, ctx, ownerAddress)
	Require(t, streamer.Start(ctx))
	defer streamer.StopAndWait()
	Require(t, exec.Start(ctx))
	defer exec.StopAndWait()
	head := messageCount(t, streamer)

	// The live feed has parked head+2 and head+3 with content the archive's chunk does not carry.
	live := divergentFeedMessages(head+2, 2)
	Require(t, streamer.AddBroadcastMessages(live))

	// The chunk covers head..head+3, so it overlaps both queued messages.
	backfill(t, streamer, backfillFeedMessages(head, 4), 2)

	if got := messageCount(t, streamer); got != head+4 {
		t.Fatalf("message count is %v, expected %v", got, head+4)
	}
	if pending := streamer.FeedPendingMessageCount(); pending != 0 {
		t.Fatalf("feed pending count is %v, expected the queue to be consumed", pending)
	}
	for i, msg := range live {
		stored, err := streamer.GetMessage(head + 2 + arbutil.MessageIndex(i)) // #nosec G115
		Require(t, err)
		if !bytes.Equal(stored.Message.L2msg, msg.Message.Message.L2msg) {
			t.Fatalf("message %v holds the archive's copy, expected the live feed's", head+2+arbutil.MessageIndex(i)) // #nosec G115
		}
	}
}

// TestAddBroadcastBackfillMessagesRefusesDivergentChunk pins that a chunk disagreeing with a stored
// message is dropped whole, without error and without touching the database.
func TestAddBroadcastBackfillMessagesRefusesDivergentChunk(t *testing.T) {
	ownerAddress := common.HexToAddress("0x1111111111111111111111111111111111111111")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	exec, streamer, _, _ := NewTransactionStreamerForTest(t, ctx, ownerAddress)
	Require(t, streamer.Start(ctx))
	defer streamer.StopAndWait()
	Require(t, exec.Start(ctx))
	defer exec.StopAndWait()
	head := messageCount(t, streamer)

	backfill(t, streamer, backfillFeedMessages(head, 4), 4)
	stored := head + 4
	original, err := streamer.GetMessage(head + 2)
	Require(t, err)

	// An aligned chunk that matches below head+2, differs there, and carries new messages above.
	chunk := backfillFeedMessages(head, 8)
	chunk[2] = divergentFeedMessages(head+2, 1)[0]
	if _, err := streamer.AddBroadcastBackfillMessages(chunk); !errors.Is(err, broadcastclient.ErrBackfillDiverged) {
		t.Fatalf("got %v, expected the divergent chunk to be reported as such", err)
	}

	if got := messageCount(t, streamer); got != stored {
		t.Fatalf("message count is %v, expected %v: a divergent chunk must not be written", got, stored)
	}
	after, err := streamer.GetMessage(head + 2)
	Require(t, err)
	if !reflect.DeepEqual(original, after) {
		t.Fatalf("stored message %v changed from %+v to %+v", head+2, original, after)
	}
}

// divergentFeedMessages builds messages that disagree with backfillFeedMessages at the same indices.
func divergentFeedMessages(first arbutil.MessageIndex, count int) []*message.BroadcastFeedMessage {
	messages := backfillFeedMessages(first, count)
	for _, msg := range messages {
		msg.Message.Message = &arbostypes.L1IncomingMessage{
			Header: &arbostypes.L1IncomingMessageHeader{Timestamp: 1},
			L2msg:  []byte{1},
		}
	}
	return messages
}

// TestAddBroadcastBackfillMessagesHoldsDuringFeedReorg pins that a backfill never writes while the
// live feed is reorging: a chunk starting below the reorg point would otherwise take the confirmed
// path through addMessagesAndEndBatchImpl, splice the reorging queue after the archive's history,
// and clear the reorg state.
func TestAddBroadcastBackfillMessagesHoldsDuringFeedReorg(t *testing.T) {
	ownerAddress := common.HexToAddress("0x1111111111111111111111111111111111111111")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	exec, streamer, _, _ := NewTransactionStreamerForTest(t, ctx, ownerAddress)
	Require(t, streamer.Start(ctx))
	defer streamer.StopAndWait()
	Require(t, exec.Start(ctx))
	defer exec.StopAndWait()
	head := messageCount(t, streamer)

	backfill(t, streamer, backfillFeedMessages(head, 6), 6)
	stored := head + 6

	// The feed reorgs from head+2 with a different history, which the streamer parks unwritten.
	reorged := divergentFeedMessages(head+2, 8)
	Require(t, streamer.AddBroadcastMessages(reorged))
	if got := messageCount(t, streamer); got != stored {
		t.Fatalf("message count is %v, expected the reorging feed not to be written", got)
	}
	if !streamer.broadcasterQueuedMessagesActiveReorg {
		t.Fatal("expected the feed reorg to be pending")
	}
	pending := streamer.FeedPendingMessageCount()

	// An archive chunk aligned below the reorg point still carries the old history.
	if _, err := streamer.AddBroadcastBackfillMessages(backfillFeedMessages(head, 8)); !errors.Is(err, broadcastclient.ErrBackfillFeedReorgPending) {
		t.Fatalf("got %v, expected the pending feed reorg to be reported", err)
	}

	if got := messageCount(t, streamer); got != stored {
		t.Fatalf("message count is %v, expected %v: the backfill must not write during a feed reorg", got, stored)
	}
	if !streamer.broadcasterQueuedMessagesActiveReorg {
		t.Fatal("the backfill cleared the pending feed reorg")
	}
	if got := streamer.FeedPendingMessageCount(); got != pending {
		t.Fatalf("feed pending count is %v, expected the reorging queue to stay at %v", got, pending)
	}
}
