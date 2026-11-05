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
)

func TestEqualBig(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb}
	e.EqualBig(big.NewInt(5), big.NewInt(5))
	if tb.errCount() != 0 {
		t.Fatalf("equal values must not record errors, got %d", tb.errCount())
	}
	for _, tc := range []struct{ expected, actual *big.Int }{
		{big.NewInt(5), big.NewInt(6)},
		{big.NewInt(5), nil},
		{nil, big.NewInt(5)},
		{nil, nil},
	} {
		tb := &recordingT{}
		e := &Env{t: tb}
		done := make(chan struct{})
		go func() {
			defer close(done)
			e.EqualBig(tc.expected, tc.actual)
		}()
		<-done
		if tb.errCount() != 1 {
			t.Fatalf("EqualBig(%v, %v) must record exactly 1 error, got %d", tc.expected, tc.actual, tb.errCount())
		}
	}
}

func TestEqual(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb}
	e.Equal(42, 42)
	if tb.errCount() != 0 {
		t.Fatalf("equal values must not record errors, got %d", tb.errCount())
	}

	tb2 := &recordingT{}
	e2 := &Env{t: tb2}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e2.Equal(42, 43)
	}()
	<-done
	if tb2.errCount() != 1 {
		t.Fatalf("unequal values must record exactly 1 error, got %d", tb2.errCount())
	}
}

func TestWaitFor(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}
	e.WaitFor("condition already true", func() bool { return true })
	if tb.errCount() != 0 {
		t.Fatalf("satisfied condition must not record errors, got %d", tb.errCount())
	}

	tb2 := &recordingT{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e2 := &Env{t: tb2, Ctx: ctx}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e2.WaitFor("never satisfied", func() bool { return false })
	}()
	<-done
	if tb2.errCount() != 1 {
		t.Fatalf("cancelled wait must record exactly 1 error, got %d", tb2.errCount())
	}
	if !strings.Contains(tb2.errors[0], "never satisfied") {
		t.Fatalf("failure must name the condition, got %q", tb2.errors[0])
	}
}

func TestWaitForWallClockReturnsAfterT(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}
	want := time.Now().Add(100 * time.Millisecond)
	e.WaitForWallClock(want)
	if time.Now().Before(want) {
		t.Fatalf("returned before %v", want)
	}
	if tb.errCount() != 0 {
		t.Fatalf("recorded %d errors, want none", tb.errCount())
	}
}

func TestWaitForWallClockReturnsAtOnceForAPastTime(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}
	start := time.Now()
	e.WaitForWallClock(start.Add(-time.Second))
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("waited %v for a time already past", waited)
	}
	if tb.errCount() != 0 {
		t.Fatalf("recorded %d errors, want none", tb.errCount())
	}
}

func TestWaitForWallClockFailsPastTheDeadline(t *testing.T) {
	tb := &recordingT{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	e := &Env{t: tb, Ctx: ctx}
	start := time.Now()
	runIsolated(func() { e.WaitForWallClock(time.Now().Add(time.Hour)) })
	if waited := time.Since(start); waited > 10*time.Second {
		t.Fatalf("waited %v before failing", waited)
	}
	if tb.errCount() != 1 {
		t.Fatalf("recorded %d errors, want 1", tb.errCount())
	}
}

func TestWaitForWallClockFailsWhenCtxEndsFirst(t *testing.T) {
	tb := &recordingT{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e := &Env{t: tb, Ctx: ctx}
	runIsolated(func() { e.WaitForWallClock(time.Now().Add(time.Hour)) })
	if tb.errCount() != 1 {
		t.Fatalf("recorded %d errors, want 1", tb.errCount())
	}
}

func TestEnvGoAssertionRecordsAndExits(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}
	e.Go(func() error {
		e.Require(errors.New("boom"))
		return nil
	})
	e.wait(context.Background())
	if tb.errCount() != 1 {
		t.Fatalf("assertion in env.Go should record exactly 1 error, got %d", tb.errCount())
	}
	lateAssert(e, "late")
	if tb.errCount() != 1 {
		t.Fatalf("assertion on a dead env must be dropped, got %d", tb.errCount())
	}
}

// lateAssert runs e.Require on a goroutine and joins it; on a dead env the
// guard must drop the failure and Goexit.
func lateAssert(e *Env, msg string) {
	runIsolated(func() { e.Require(errors.New(msg)) })
}

// runIsolated runs fn on its own goroutine and joins it, so a failed assertion
// unwinds that goroutine via Goexit instead of killing the calling test.
func runIsolated(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	<-done
}

func TestEnvGoGoexitCancelsCtx(t *testing.T) {
	tb := &recordingT{}
	e := newEnv(tb, context.Background(), Spec{})
	e.Go(func() error {
		tb.FailNow()
		return nil
	})
	select {
	case <-e.Ctx.Done():
	case <-time.After(5 * time.Second): //nolint:forbidigo // deadline for a hang
		t.Fatal("a Goexit in env.Go must cancel env.Ctx")
	}
	e.wait(context.Background())
	if tb.errCount() != 0 {
		t.Fatalf("FailNow already reported the failure, got %d extra errors: %v", tb.errCount(), tb.errors)
	}
}

func TestGroupWorkerGoexitCancelsCtx(t *testing.T) {
	tb := &recordingT{}
	e := newEnv(tb, context.Background(), Spec{})
	g := e.Group()
	g.Go(func(context.Context) error {
		tb.FailNow()
		return nil
	})
	g.Go(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	select {
	case <-e.Ctx.Done():
	case <-time.After(5 * time.Second): //nolint:forbidigo // deadline for a hang
		t.Fatal("a Goexit in a Group worker must cancel env.Ctx")
	}
	g.Wait()
	e.wait(context.Background())
	if tb.errCount() != 0 {
		t.Fatalf("FailNow already reported the failure, got %d extra errors: %v", tb.errCount(), tb.errors)
	}
}

func TestGroupWaitJoinsEveryWorker(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}
	var finished atomic.Int64

	g := e.Group()
	for range 5 {
		g.Go(func(context.Context) error { finished.Add(1); return nil })
	}
	g.Wait()

	if got := finished.Load(); got != 5 {
		t.Fatalf("Wait must join every worker, got %d of 5", got)
	}
	if tb.errCount() != 0 {
		t.Fatalf("a clean group must not record errors, got %d: %v", tb.errCount(), tb.errors)
	}
}

func TestGroupWaitReportsFirstErrorAndCancelsSiblings(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}

	g := e.Group()
	released := make(chan struct{})
	g.Go(func(ctx context.Context) error {
		<-ctx.Done() // only the sibling's failure can release this
		close(released)
		return ctx.Err()
	})
	g.Go(func(context.Context) error { return errors.New("worker failed") })

	runIsolated(g.Wait)

	select {
	case <-released:
	default:
		t.Fatal("sibling did not observe group cancellation")
	}
	if tb.errCount() != 1 {
		t.Fatalf("a worker error must record exactly 1 error, got %d: %v", tb.errCount(), tb.errors)
	}
	if !strings.Contains(tb.errors[0], "worker failed") {
		t.Fatalf("report must name the worker error, got %q", tb.errors[0])
	}
}

func TestGroupWaitReportsPanicAsError(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}

	g := e.Group()
	g.Go(func(context.Context) error { panic("boom") })
	runIsolated(g.Wait)

	if tb.errCount() != 1 {
		t.Fatalf("a panicking worker must report exactly 1 error, got %d: %v", tb.errCount(), tb.errors)
	}
	if !strings.Contains(tb.errors[0], "boom") {
		t.Fatalf("report must carry the panic value, got %q", tb.errors[0])
	}
}

func TestGroupWaitSuppressesCtxErrorsAtShutdown(t *testing.T) {
	tb := &recordingT{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e := &Env{t: tb, Ctx: ctx}

	g := e.Group()
	g.Go(func(context.Context) error { return context.Canceled })
	runIsolated(g.Wait)

	if tb.errCount() != 0 {
		t.Fatalf("ctx errors during shutdown must be suppressed, got %d: %v", tb.errCount(), tb.errors)
	}
}

func TestGroupWaitAbortsOnCtxCancelWithStuckWorker(t *testing.T) {
	tb := &recordingT{}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Env{t: tb, Ctx: ctx}

	g := e.Group()
	release := make(chan struct{})
	defer close(release)
	g.Go(func(context.Context) error { <-release; return nil }) // ignores its ctx
	cancel()

	saved := envWaitTimeout
	envWaitTimeout = 20 * time.Millisecond
	defer func() { envWaitTimeout = saved }()

	runIsolated(g.Wait) // must not block on errgroup alone

	if tb.errCount() != 1 {
		t.Fatalf("aborted wait must report exactly 1 error, got %d: %v", tb.errCount(), tb.errors)
	}
	if !strings.Contains(tb.errors[0], "ignored ctx") {
		t.Fatalf("report must name the stuck workers, got %q", tb.errors[0])
	}
}

// TestGroupWaitAbortKeepsCapturedError guards the one path where an error could
// vanish: the join never completes, so Wait must fall back on what the group
// already recorded.
func TestGroupWaitAbortKeepsCapturedError(t *testing.T) {
	tb := &recordingT{}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Env{t: tb, Ctx: ctx}

	g := e.Group()
	failed := make(chan struct{})
	g.Go(func(context.Context) error { defer close(failed); return errors.New("send failed") })
	<-failed
	release := make(chan struct{})
	defer close(release)
	g.Go(func(context.Context) error { <-release; return nil }) // ignores its ctx
	cancel()

	saved := envWaitTimeout
	envWaitTimeout = 20 * time.Millisecond
	defer func() { envWaitTimeout = saved }()

	runIsolated(g.Wait)

	if tb.errCount() != 2 {
		t.Fatalf("want the stuck-worker report and the captured error, got %d: %v", tb.errCount(), tb.errors)
	}
	if !strings.Contains(strings.Join(tb.errors, "\n"), "send failed") {
		t.Fatalf("captured worker error must survive the abort, got %v", tb.errors)
	}
}

// TestGroupErrorRecordedAfterWaitAbortsSurfacesAtTeardown covers the gap between
// "Wait was called" and "Wait reported": the abort names the stuck worker while
// firstErr is still nil, and the worker's error only lands afterwards.
func TestGroupErrorRecordedAfterWaitAbortsSurfacesAtTeardown(t *testing.T) {
	tb := &recordingT{}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Env{t: tb, Ctx: ctx}

	g := e.Group()
	release := make(chan struct{})
	g.Go(func(context.Context) error { <-release; return errors.New("late failure") })
	cancel()

	saved := envWaitTimeout
	envWaitTimeout = 20 * time.Millisecond
	defer func() { envWaitTimeout = saved }()

	runIsolated(g.Wait) // aborts on the stuck worker, nothing captured yet
	close(release)      // record() lands before goWG.Done, so teardown sees it
	envWaitTimeout = saved
	e.wait(context.Background())

	joined := strings.Join(tb.errors, "\n")
	if tb.errCount() != 2 {
		t.Fatalf("want the stuck-worker report and the late error, got %d: %v", tb.errCount(), tb.errors)
	}
	if !strings.Contains(joined, "late failure") || !strings.Contains(joined, "recorded after Wait returned") {
		t.Fatalf("teardown must name the late error and why it was missed, got %v", tb.errors)
	}
}

func TestGroupAfterTeardownIsDropped(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}
	e.wait(context.Background()) // env is now dead

	reached := false
	runIsolated(func() {
		e.Group() // must Goexit rather than register or touch goWG
		reached = true
	})

	if reached {
		t.Error("env.Group after teardown must not return to its caller")
	}
	if tb.errCount() != 0 {
		t.Errorf("dropping a post-teardown group must not report, got %v", tb.errors)
	}
}

func TestUnwaitedGroupErrorSurfacesAtTeardown(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}

	g := e.Group()
	g.Go(func(context.Context) error { return errors.New("swallowed") })
	e.wait(context.Background()) // scenario forgot g.Wait()

	if tb.errCount() != 1 {
		t.Fatalf("teardown must surface an unwaited group's error, got %d: %v", tb.errCount(), tb.errors)
	}
	if !strings.Contains(tb.errors[0], "swallowed") || !strings.Contains(tb.errors[0], "Wait was never called") {
		t.Fatalf("report must name the error and the missing Wait, got %q", tb.errors[0])
	}
}

// TestTeardownReportsLeakedGroupWorker proves group workers are counted by goWG,
// so the existing leak reporting covers them.
func TestTeardownReportsLeakedGroupWorker(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}

	g := e.Group()
	release := make(chan struct{})
	defer close(release)
	g.Go(func(context.Context) error { <-release; return nil })

	saved := envWaitTimeout
	envWaitTimeout = 20 * time.Millisecond
	defer func() { envWaitTimeout = saved }()

	e.wait(context.Background())

	if tb.errCount() != 1 {
		t.Fatalf("a leaked group worker must report exactly 1 error, got %d: %v", tb.errCount(), tb.errors)
	}
	if !strings.Contains(tb.errors[0], "still running") {
		t.Fatalf("report must name the in-flight goroutine, got %q", tb.errors[0])
	}
}

func TestGroupGoAfterWaitPanics(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}

	g := e.Group()
	g.Go(func(context.Context) error { return nil })
	g.Wait()

	mustPanic(t, "called after Wait", func() {
		g.Go(func(context.Context) error { return nil })
	})
}

func TestEnvGoRecoversAndReportsPanic(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb}
	e.Go(func() error { panic("boom") })
	e.wait(context.Background())
	if tb.errCount() != 1 {
		t.Fatalf("panic in env.Go should report exactly 1 error, got %d", tb.errCount())
	}
}

func TestEnvGoSuppressesCtxErrorsOnlyAtShutdown(t *testing.T) {
	// ctx done (teardown): ctx errors are noise → suppressed.
	tb := &recordingT{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e := &Env{t: tb, Ctx: ctx}
	e.Go(func() error { return context.Canceled })
	e.Go(func() error { return fmt.Errorf("shutting down: %w", context.DeadlineExceeded) })
	e.wait(context.Background())
	if tb.errCount() != 0 {
		t.Fatalf("ctx errors during shutdown must be suppressed, got %d reports", tb.errCount())
	}

	// ctx live (mid-test): a wrapped deadline is a real failure → reported.
	tb2 := &recordingT{}
	e2 := &Env{t: tb2, Ctx: context.Background()}
	e2.Go(func() error { return fmt.Errorf("rpc timed out: %w", context.DeadlineExceeded) })
	e2.wait(context.Background())
	if tb2.errCount() != 1 {
		t.Fatalf("mid-test deadline error must be reported, got %d", tb2.errCount())
	}
}

func TestEnvGoReportsRealError(t *testing.T) {
	tb := &recordingT{}
	e := newEnv(tb, context.Background(), Spec{})
	e.Go(func() error { return errors.New("real failure") })
	e.wait(context.Background())
	if tb.errCount() != 1 {
		t.Fatalf("real env.Go error should report exactly 1 error, got %d", tb.errCount())
	}
	if !errors.Is(e.Ctx.Err(), context.Canceled) {
		t.Fatalf("real env.Go error must cancel env.Ctx, got %v", e.Ctx.Err())
	}
}

func TestAssertionFailureCancelsCtx(t *testing.T) {
	tb := &recordingT{}
	e := newEnv(tb, context.Background(), Spec{})
	e.Require(nil)
	if e.Ctx.Err() != nil {
		t.Fatalf("passing assertion must not cancel env.Ctx, got %v", e.Ctx.Err())
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.Require(errors.New("boom"))
	}()
	<-done
	if !errors.Is(e.Ctx.Err(), context.Canceled) {
		t.Fatalf("failed assertion must cancel env.Ctx, got %v", e.Ctx.Err())
	}
	if tb.errCount() != 1 {
		t.Fatalf("want 1 recorded error, got %d", tb.errCount())
	}
}

func TestAssertionDroppedAfterWait(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb}
	e.wait(context.Background()) // no goroutines: closes done immediately and marks dead
	lateAssert(e, "late error")
	if tb.errCount() != 0 {
		t.Fatalf("assertion after Wait must be dropped, got %d", tb.errCount())
	}
}

func TestEnvWaitCtxCancelReportsInFlight(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb}
	release := make(chan struct{})
	defer close(release)
	e.Go(func() error { <-release; return nil }) // would outlive a normal wait

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // run aborting before Wait

	e.wait(ctx)
	if tb.errCount() != 1 {
		t.Fatalf("ctx-cancel with in-flight goroutine should report once, got %d", tb.errCount())
	}
	lateAssert(e, "after abort") // dead flag set by the ctx path → dropped
	if tb.errCount() != 1 {
		t.Fatalf("dead env should drop later reports, got %d", tb.errCount())
	}
}

func TestEnvWaitCtxCancelQuietWhenIdle(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	e.wait(ctx) // no in-flight goroutines: abort is not a failure
	if tb.errCount() != 0 {
		t.Fatalf("idle ctx-cancel must not report an error, got %d", tb.errCount())
	}
}

func TestEnvWaitTimeoutReportsAndMarksDead(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb}
	release := make(chan struct{})
	defer close(release)
	e.Go(func() error { <-release; return nil }) // outlives the wait timeout

	saved := envWaitTimeout
	envWaitTimeout = 20 * time.Millisecond
	defer func() { envWaitTimeout = saved }()

	e.wait(context.Background())
	if tb.errCount() != 1 {
		t.Fatalf("timeout should report exactly 1 error, got %d", tb.errCount())
	}
	lateAssert(e, "after timeout") // dead flag set by the timeout path → dropped
	if tb.errCount() != 1 {
		t.Fatalf("dead env should drop later reports, got %d", tb.errCount())
	}
}

func TestFollowerHelperOnSingleNodeEnvFails(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.Follower()
	}()
	<-done
	if tb.errCount() != 1 {
		t.Fatalf("follower helper on a single-node env must record exactly 1 error, got %d", tb.errCount())
	}
	if !strings.Contains(tb.errors[0], "systest.WithFollower()") {
		t.Fatalf("failure must point at WithFollower, got %q", tb.errors[0])
	}
}

// TestL1HelperOnL2OnlyEnvFails pins the requireL1 guard: L1 helpers on an
// L2-only scenario fail with a pointer to WithL1.
func TestL1HelperOnL2OnlyEnvFails(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.LookupL2Tx(nil)
	}()
	<-done
	if tb.errCount() != 1 {
		t.Fatalf("L1 helper on an L2-only env must record exactly 1 error, got %d", tb.errCount())
	}
	if !strings.Contains(tb.errors[0], "systest.WithL1()") {
		t.Fatalf("failure must point at WithL1, got %q", tb.errors[0])
	}
}

func TestL1HTTPEndpointWithoutOptionFails(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, L1: &L1Handle{}}
	e.L1.e = e
	runIsolated(func() { e.L1.HTTPEndpoint() })
	if tb.errCount() != 1 {
		t.Fatalf("HTTPEndpoint without OverHTTP must record exactly 1 error, got %d", tb.errCount())
	}
	if !strings.Contains(tb.errors[0], "systest.WithL1(systest.OverHTTP())") {
		t.Fatalf("failure must point at OverHTTP, got %q", tb.errors[0])
	}
}

// TestWaitForL1StateSatisfied asserts the wait returns before any parent-chain call.
func TestWaitForL1StateSatisfied(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background(), L1: &L1Handle{}}
	calls := 0
	e.WaitForL1State("condition already true", func() bool {
		calls++
		return true
	})
	if tb.errCount() != 0 {
		t.Fatalf("satisfied condition must not record errors, got %d", tb.errCount())
	}
	if calls != 1 {
		t.Fatalf("satisfied condition must be evaluated once, got %d", calls)
	}
}

func TestWaitForL1StateOnL2OnlyEnvFails(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.WaitForL1State("never reached", func() bool { return true })
	}()
	<-done
	if tb.errCount() != 1 {
		t.Fatalf("L1 wait on an L2-only env must record exactly 1 error, got %d", tb.errCount())
	}
	if !strings.Contains(tb.errors[0], "systest.WithL1()") {
		t.Fatalf("failure must point at WithL1, got %q", tb.errors[0])
	}
}
