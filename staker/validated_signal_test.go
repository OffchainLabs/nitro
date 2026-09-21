// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package staker

import (
	"testing"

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
