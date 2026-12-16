// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package changefeedtest

import (
	"testing"

	"github.com/offchainlabs/nitro/util/testhelpers"
)

// RequireSignal fails unless ch already holds a signal. Blocking instead would
// turn a missing signal into a timeout rather than a failure.
func RequireSignal(t *testing.T, ch <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-ch:
	default:
		testhelpers.FailImpl(t, name, "was not signalled")
	}
}

// RequireNoSignal fails if ch holds a signal.
func RequireNoSignal(t *testing.T, ch <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-ch:
		testhelpers.FailImpl(t, name, "was signalled")
	default:
	}
}

// Drain clears any pending signal, so the next assertion sees only what the
// step under test produced.
func Drain(chans ...<-chan struct{}) {
	for _, ch := range chans {
		select {
		case <-ch:
		default:
		}
	}
}
