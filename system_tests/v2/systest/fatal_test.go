// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
)

// expectingFollower returns a follower that reads from a feed, so its waits don't mine blocks
// on a parent chain that the test doesn't have.
func expectingFollower(e *Env, fatals *expectedFatals, unstarted bool) *L2Handle {
	nodeCfg := &arbnode.Config{}
	nodeCfg.Feed.Input.URL = []string{"ws://feed.invalid"}
	boot := &nodeBoot{nodeCfg: nodeCfg, execCfg: &gethexec.Config{}, fatals: fatals}
	return &L2Handle{ChainHandle: ChainHandle{e: e, name: "follower"}, boot: boot, unstarted: unstarted}
}

// waitForFatal runs `h.WaitForFatal` on its own goroutine, so a failure's `Goexit` ends only
// that goroutine.
func waitForFatal(h *L2Handle) (err error, returned bool) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		err = h.WaitForFatal()
		returned = true
	}()
	<-done
	return err, returned
}

func TestWaitForFatalReturnsTheFirstFatal(t *testing.T) {
	tb := &recordingT{}
	e := newEnv(tb, context.Background(), Spec{})
	fatals := newExpectedFatals()
	first, second := errors.New("first"), errors.New("second")
	fatalCh := make(chan error, 2)
	fatalCh <- first
	fatalCh <- second
	startFatalWatcher(context.Background(), fatalCh, fatals.record)()
	err, returned := waitForFatal(expectingFollower(e, fatals, false))
	if !returned || !errors.Is(err, first) {
		t.Fatalf("WaitForFatal = %v, returned %v, want the first fatal", err, returned)
	}
}

func TestWaitForFatalFails(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fatals    *expectedFatals
		unstarted bool
		want      string
	}{
		{"without ExpectsFatal", nil, false, "didn't declare ExpectsFatal"},
		{"before Start", newExpectedFatals(), true, "call Start before WaitForFatal"},
		{"when env.Ctx ends", newExpectedFatals(), false, "waiting for follower a fatal error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tb := &recordingT{}
			e := newEnv(tb, context.Background(), Spec{})
			e.cancel()
			if _, returned := waitForFatal(expectingFollower(e, tc.fatals, tc.unstarted)); returned {
				t.Fatal("WaitForFatal returned")
			}
			if tb.errCount() != 1 || !strings.Contains(tb.errors[0], tc.want) {
				t.Fatalf("recorded %q, want one error containing %q", tb.errors, tc.want)
			}
		})
	}
}

func TestWaitFailedNamesTheRecordedFatal(t *testing.T) {
	e := newEnv(&recordingT{}, context.Background(), Spec{})
	fatals := newExpectedFatals()
	fatals.record(errors.New("inbox reader: halted"))
	e.L2Followers = []*L2Handle{expectingFollower(e, fatals, false)}
	err := e.waitFailed(waitSpec{node: "follower", desc: "a block"}, "", time.Now(), context.DeadlineExceeded, false)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "follower had a fatal: inbox reader: halted") {
		t.Fatalf("waitFailed = %v, want the deadline and the follower's fatal", err)
	}
}
