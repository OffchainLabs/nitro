// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestBackoffUntilSucceedsImmediately(t *testing.T) {
	calls := atomic.Int64{}
	err := defaultBackoff.until(t.Context(), func() (bool, error) {
		calls.Add(1)
		return true, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 call, got %d", got)
	}
}

func TestBackoffUntilReturnsFnError(t *testing.T) {
	sentinel := errors.New("boom")
	calls := atomic.Int64{}
	err := defaultBackoff.until(t.Context(), func() (bool, error) {
		calls.Add(1)
		return false, sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("got %v, want %v", err, sentinel)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("fn must not retry after error; got %d calls", got)
	}
}

func TestBackoffUntilReturnsCtxErrOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	b := backoff{initial: time.Millisecond, max: time.Millisecond, factor: 1.5}
	err := b.until(ctx, func() (bool, error) { return false, nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

func TestBackoffUntilNotifiedWakesOnSignal(t *testing.T) {
	signal := make(chan struct{}, 1)
	// With an hour-long delay, only the signal can cause a second call.
	b := backoff{initial: time.Hour, max: time.Hour, factor: 1}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	calls := 0
	err := b.untilNotified(ctx, signal, func() (bool, error) {
		calls++
		if calls == 1 {
			signal <- struct{}{}
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
