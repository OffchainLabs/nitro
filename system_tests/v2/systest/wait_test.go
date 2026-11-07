// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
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

func TestBackoffUntilWakesOnSignal(t *testing.T) {
	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	calls := 0
	// With an hour-long delay, only the wake can cause a second check.
	b := backoff{initial: time.Hour, max: time.Hour, factor: 1}
	err := b.until(ctx, func() (bool, error) {
		calls++
		if calls == 1 {
			wake <- struct{}{}
			return false, nil
		}
		return true, nil
	}, wake)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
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

func TestAwaitWakesOnSignal(t *testing.T) {
	signal := make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	e := &Env{t: &recordingT{}, Ctx: ctx}
	calls := 0
	// With an hour-long delay, only the signal can cause a second check.
	err := e.awaitWith(backoff{initial: time.Hour, max: time.Hour, factor: 1}, waitSpec{
		desc:    "a condition that a signal reports",
		signals: []<-chan struct{}{signal},
		check: func() (bool, string, error) {
			calls++
			if calls == 1 {
				signal <- struct{}{}
				return false, "", nil
			}
			return true, "", nil
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAwaitDrivesOnlyWithoutProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	e := &Env{t: &recordingT{}, Ctx: ctx}
	checks, drives := 0, 0
	err := e.await(waitSpec{
		desc: "a value that moves for three rounds, then stalls",
		check: func() (bool, string, error) {
			checks++
			return drives == 2, fmt.Sprint(min(checks, 3)), nil
		},
		drive: func(context.Context) error {
			if checks < 4 {
				t.Errorf("drove after %d checks, while the value was still moving", checks)
			}
			drives++
			return nil
		},
	})
	if err != nil {
		t.Fatalf("await: %v", err)
	}
}

func TestAwaitFailureNamesNodeTargetAndLastValue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	e := &Env{t: &recordingT{}, Ctx: ctx}
	err := e.await(waitSpec{
		node:  "follower1",
		desc:  "batch count at least 6",
		check: func() (bool, string, error) { return false, "4", nil },
	})
	want := "waiting for follower1 batch count at least 6 (last 4, after "
	if err == nil || !strings.HasPrefix(err.Error(), want) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want a deadline error starting %q", err, want)
	}
}

func TestAwaitCheckErrorKeepsTheLastValue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	e := &Env{t: &recordingT{}, Ctx: ctx}
	sentinel := errors.New("boom")
	checks := 0
	err := e.await(waitSpec{
		desc: "a staked assertion on the rollup",
		check: func() (bool, string, error) {
			checks++
			if checks == 1 {
				return false, "stakers=0", nil
			}
			return false, "", sentinel
		},
	})
	want := "waiting for a staked assertion on the rollup (last stakers=0, after "
	if err == nil || !strings.HasPrefix(err.Error(), want) || !errors.Is(err, sentinel) {
		t.Fatalf("got %v, want the check error starting %q", err, want)
	}
}

func TestAwaitHintsAtAStillL1(t *testing.T) {
	h := newTestL1(t)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	e := &Env{t: &recordingT{}, Ctx: ctx, L1: h}
	err := e.await(waitSpec{
		desc:   "a condition that needs parent-chain blocks",
		check:  func() (bool, string, error) { return false, "", nil },
		hintL1: true,
	})
	if err == nil || !strings.Contains(err.Error(), "use WaitForL1State") {
		t.Fatalf("got %v, want the WaitForL1State hint", err)
	}
}

func TestMergeSignalsForwardsEachChannel(t *testing.T) {
	a, b := make(chan struct{}, 1), make(chan struct{}, 1)
	merged, stop := mergeSignals(a, nil, b)
	defer stop()
	for _, ch := range []chan struct{}{a, b} {
		ch <- struct{}{}
		select {
		case <-merged:
		case <-time.After(10 * time.Second): //nolint:forbidigo // hang backstop
			t.Fatal("no merged signal")
		}
	}
}

func TestWaitForParentHeadReachesTheL1Head(t *testing.T) {
	runOne(t, preBuildItem(func(env *Env) {
		env.L1.AdvanceBlocks(20)
		head := env.L1.BlockNumber()
		env.L2.WaitForParentHead(head)
		header, err := env.L2.consensus.L1Reader.LastHeaderWithError()
		env.Require(err)
		env.True(header.Number.Uint64() >= head, "L1 reader at block %d, want at least %d", header.Number, head)
	}, WithL1()))
}

func TestWaitForBlockWaitsForAFollower(t *testing.T) {
	runOne(t, preBuildItem(func(env *Env) {
		env.L2.AdvanceBlocks(3)
		n := env.L2.BlockNumber()
		header := env.Follower().WaitForBlock(n)
		env.Equal(n, header.Number.Uint64())
		env.Equal(env.L2.HeaderByNumber(header.Number).Hash(), header.Hash())
	}, WithL1(), WithFollower()))
}

func TestWaitForDelayedMessagesReadAndItsInboxEvent(t *testing.T) {
	runOne(t, preBuildItem(func(env *Env) {
		tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, big.NewInt(1), nil)
		l1Receipt := env.PostSignedTxToDelayedInbox(tx)

		// The message was delivered before the wait began, so `FromBlock` has to reach back to it.
		delivered := env.L1.WaitForEvent(ethereum.FilterQuery{
			FromBlock: l1Receipt.BlockNumber,
			Addresses: []common.Address{env.L1.Info.GetAddress("Inbox")},
		})
		env.Equal(l1Receipt.TxHash, delivered.TxHash)
		n := delivered.Topics[1].Big().Uint64() + 1

		header := env.L2.WaitForDelayedMessagesRead(n)
		env.EqualBig(header.Number, env.L2.WaitForReceipt(tx.Hash()).BlockNumber, "block that executed the posted tx")
		parent := env.L2.HeaderByNumber(new(big.Int).Sub(header.Number, common.Big1))
		env.True(parent.Nonce.Uint64() < n, "the returned header isn't the first to read the message")
	}, WithL1()))
}

func TestExternalParentChainOnlyFollowerDrivesItsParent(t *testing.T) {
	if !(&L2Handle{parentChainOnly: true}).drivesParent() {
		t.Fatal("drivesParent = false for an external ParentChainOnly follower, want true")
	}
	if (&L2Handle{}).drivesParent() {
		t.Fatal("drivesParent = true for an external follower that reads a feed, want false")
	}
}
