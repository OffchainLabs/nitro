// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package changefeed

import (
	"testing"
	"time"

	"github.com/offchainlabs/nitro/util/changefeed/changefeedtest"
)

func TestFeedNotifiesEverySubscriber(t *testing.T) {
	var feed Feed

	first, unsubscribeFirst := feed.Subscribe()
	second, unsubscribeSecond := feed.Subscribe()
	defer unsubscribeSecond()

	feed.Notify()
	changefeedtest.RequireSignal(t, first, "first subscriber")
	changefeedtest.RequireSignal(t, second, "second subscriber")

	unsubscribeFirst()
	feed.Notify()
	changefeedtest.RequireNoSignal(t, first, "unsubscribed subscriber")
	changefeedtest.RequireSignal(t, second, "second subscriber")
}

func TestFeedDoesNotBlockOnAnIdleSubscriber(t *testing.T) {
	var feed Feed

	idle, unsubscribeIdle := feed.Subscribe()
	defer unsubscribeIdle()
	active, unsubscribeActive := feed.Subscribe()
	defer unsubscribeActive()

	notified := make(chan struct{})
	go func() {
		defer close(notified)
		for range 3 {
			feed.Notify()
		}
	}()
	select {
	case <-notified:
	case <-time.After(5 * time.Second):
		t.Fatal("notify blocked on a subscriber that never receives")
	}

	changefeedtest.RequireSignal(t, idle, "idle subscriber")
	changefeedtest.RequireNoSignal(t, idle, "idle subscriber")
	changefeedtest.RequireSignal(t, active, "active subscriber")
}
