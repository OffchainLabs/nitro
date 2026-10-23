// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbnode

import (
	"context"
	"testing"
	"time"
)

func startSyncMonitorForTest(t *testing.T, streamer *TransactionStreamer, coordinator *SeqCoordinator, feedInputEnabled bool, feedWaitTimeout time.Duration) *SyncMonitor {
	t.Helper()
	config := TestSyncMonitorConfig
	config.FeedWaitTimeout = feedWaitTimeout
	monitor := NewSyncMonitor(func() *SyncMonitorConfig { return &config })
	monitor.Initialize(nil, streamer, coordinator, feedInputEnabled)
	monitor.Start(context.Background())
	t.Cleanup(monitor.StopAndWait)
	return monitor
}

func waitForSyncTarget(t *testing.T, monitor *SyncMonitor) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for monitor.SyncTargetMessageCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("sync target never became nonzero")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func expectSyncedEventually(t *testing.T, monitor *SyncMonitor, why string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !monitor.Synced() {
		if time.Now().After(deadline) {
			t.Fatalf("node never reported synced: %s", why)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSyncMonitorWaitsForFirstFeedMessage(t *testing.T) {
	streamer, cleanup := startTransactionStreamerForTest(t)
	defer cleanup()
	head := messageCount(t, streamer)

	monitor := startSyncMonitorForTest(t, streamer, nil, true, time.Hour)
	waitForSyncTarget(t, monitor)
	time.Sleep(10 * TestSyncMonitorConfig.MsgLag)
	if monitor.Synced() {
		t.Fatal("node with a feed input reported synced before receiving any feed message")
	}
	if waiting, _ := monitor.FullSyncProgressMap()["waitingForFirstFeedMessage"].(bool); !waiting {
		t.Fatal("sync progress should report that the node is waiting for its first feed message")
	}

	Require(t, streamer.AddBroadcastMessages(backfillFeedMessages(head, 1)))
	expectSyncedEventually(t, monitor, "a feed message arrived")
	if _, ok := monitor.FullSyncProgressMap()["waitingForFirstFeedMessage"]; ok {
		t.Fatal("sync progress still reports waiting for the feed after a feed message arrived")
	}
}

func TestSyncMonitorFeedWaitTimeout(t *testing.T) {
	streamer, cleanup := startTransactionStreamerForTest(t)
	defer cleanup()

	monitor := startSyncMonitorForTest(t, streamer, nil, true, 50*time.Millisecond)
	waitForSyncTarget(t, monitor)
	time.Sleep(200 * time.Millisecond)
	if monitor.Synced() {
		t.Fatal("feed wait timed out before the feed client started")
	}

	monitor.MarkFeedStarted()
	expectSyncedEventually(t, monitor, "the feed wait timed out")
}

func TestSyncMonitorWithoutFeedInputDoesNotWait(t *testing.T) {
	streamer, cleanup := startTransactionStreamerForTest(t)
	defer cleanup()

	monitor := startSyncMonitorForTest(t, streamer, nil, false, time.Hour)
	expectSyncedEventually(t, monitor, "no feed input is configured")
}

func TestSyncMonitorWaitingForFeed(t *testing.T) {
	streamer, cleanup := startTransactionStreamerForTest(t)
	defer cleanup()

	justNow := time.Now()
	longAgo := justNow.Add(-2 * time.Hour)
	cases := []struct {
		name             string
		feedInputEnabled bool
		coordinator      *SeqCoordinator
		feedWaitTimeout  time.Duration
		feedStartedAt    *time.Time
		want             bool
	}{
		{name: "feed input, no coordinator", feedInputEnabled: true, feedWaitTimeout: time.Hour, want: true},
		{name: "feed input with coordinator", feedInputEnabled: true, coordinator: &SeqCoordinator{}, feedWaitTimeout: time.Hour},
		{name: "no feed input", feedWaitTimeout: time.Hour},
		{name: "wait disabled", feedInputEnabled: true},
		{name: "feed started within the timeout", feedInputEnabled: true, feedWaitTimeout: time.Hour, feedStartedAt: &justNow, want: true},
		{name: "feed started longer ago than the timeout", feedInputEnabled: true, feedWaitTimeout: time.Hour, feedStartedAt: &longAgo},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := SyncMonitorConfig{FeedWaitTimeout: tc.feedWaitTimeout}
			monitor := &SyncMonitor{
				config:           func() *SyncMonitorConfig { return &config },
				txStreamer:       streamer,
				coordinator:      tc.coordinator,
				feedInputEnabled: tc.feedInputEnabled,
			}
			if tc.feedStartedAt != nil {
				monitor.feedStartedAt.Store(tc.feedStartedAt)
			}
			if got := monitor.waitingForFeed(); got != tc.want {
				t.Fatalf("waitingForFeed() = %v, want %v", got, tc.want)
			}
		})
	}
}
