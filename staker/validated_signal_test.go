// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package staker

import (
	"testing"
	"time"

	"github.com/offchainlabs/nitro/util/changefeed/changefeedtest"
)

// TestSetValidatedSignalsEverySubscriber asserts that every subscriber wakes on
// an increase and on a reorg decrease, and none wakes on an unchanged count.
func TestSetValidatedSignalsEverySubscriber(t *testing.T) {
	v := &BlockValidator{}

	first, unsubscribeFirst := v.SubscribeValidated()
	defer unsubscribeFirst()
	second, unsubscribeSecond := v.SubscribeValidated()
	defer unsubscribeSecond()

	v.setValidated(7)
	changefeedtest.RequireSignal(t, first, "first subscriber on an increase")
	changefeedtest.RequireSignal(t, second, "second subscriber on an increase")

	v.setValidated(7)
	changefeedtest.RequireNoSignal(t, first, "first subscriber on an unchanged count")
	changefeedtest.RequireNoSignal(t, second, "second subscriber on an unchanged count")

	v.setValidated(3)
	changefeedtest.RequireSignal(t, first, "first subscriber on a reorg decrease")
	changefeedtest.RequireSignal(t, second, "second subscriber on a reorg decrease")
}

// TestSubscribeValidatedUnsubscribeStopsDelivery asserts that unsubscribing
// stops signals and leaves the channel open, because a closed one spins a select.
func TestSubscribeValidatedUnsubscribeStopsDelivery(t *testing.T) {
	v := &BlockValidator{}

	validated, unsubscribe := v.SubscribeValidated()
	unsubscribe()

	v.setValidated(1)
	changefeedtest.RequireNoSignal(t, validated, "an unsubscribed channel")

	select {
	case <-validated:
		t.Fatal("unsubscribed channel was closed")
	default:
	}
}

// wakeDeadline bounds how long a WaitForPos test waits for a waiter to wake.
const wakeDeadline = 5 * time.Second

// TestWaitForPosWakesOnTheSignal asserts that a waiter parked on an unvalidated
// position returns true once a later write validates it.
func TestWaitForPosWakesOnTheSignal(t *testing.T) {
	v := &BlockValidator{}

	done := make(chan bool, 1)
	go func() {
		// WaitForPos also returns true when its own timeout expires, so that
		// timeout has to outlast wakeDeadline or the timer would stand in for
		// the signal and hide a lost wakeup.
		done <- v.WaitForPos(t.Context(), 2, 10*wakeDeadline)
	}()

	select {
	case <-done:
		t.Fatal("WaitForPos returned before the count reached the position")
	case <-time.After(50 * time.Millisecond):
	}

	v.setValidated(3)
	select {
	case got := <-done:
		if !got {
			t.Error("WaitForPos reported a validated position as unvalidated")
		}
	case <-time.After(wakeDeadline):
		t.Fatal("WaitForPos did not wake on the validated-count signal")
	}
}

// TestWaitForPosWakesEveryWaiter asserts that two callers parked on the same
// unvalidated position both return true once a later write validates it.
func TestWaitForPosWakesEveryWaiter(t *testing.T) {
	v := &BlockValidator{}

	const waiters = 2
	done := make(chan bool, waiters)
	for range waiters {
		go func() { done <- v.WaitForPos(t.Context(), 2, 10*wakeDeadline) }()
	}

	select {
	case <-done:
		t.Fatal("WaitForPos returned before the count reached the position")
	case <-time.After(50 * time.Millisecond):
	}

	v.setValidated(3)
	for woken := 0; woken < waiters; woken++ {
		select {
		case got := <-done:
			if !got {
				t.Error("WaitForPos reported a validated position as unvalidated")
			}
		case <-time.After(wakeDeadline):
			t.Fatalf("only %d of %d waiters woke on the validated-count signal", woken, waiters)
		}
	}
}

// TestWaitForPosGivesUpAtTheTimeout asserts that WaitForPos reports false when
// nothing validates the position.
func TestWaitForPosGivesUpAtTheTimeout(t *testing.T) {
	v := &BlockValidator{}
	if v.WaitForPos(t.Context(), 2, time.Millisecond) {
		t.Error("WaitForPos reported an unvalidated position as validated")
	}
}
