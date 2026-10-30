// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordingT captures Errorf/Skip without failing the enclosing test. Embeds sealed
// testing.TB; the nil TB is never called — runner and testify failure path only touch stubbed methods.
type recordingT struct {
	testing.TB
	ctx     context.Context
	mu      sync.Mutex
	errors  []string
	skipped bool
}

func (r *recordingT) Context() context.Context {
	if r.ctx != nil {
		return r.ctx
	}
	return context.Background()
}

func (r *recordingT) Helper()              {}
func (r *recordingT) Name() string         { return "recordingT" }
func (r *recordingT) FailNow()             { runtime.Goexit() }
func (r *recordingT) Logf(string, ...any)  {}
func (r *recordingT) Skip(...any)          { r.mu.Lock(); r.skipped = true; r.mu.Unlock() }
func (r *recordingT) Skipf(string, ...any) { r.mu.Lock(); r.skipped = true; r.mu.Unlock() }

func (r *recordingT) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func (r *recordingT) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	runtime.Goexit()
}

func (r *recordingT) Failed() bool { return r.errCount() > 0 }

func (r *recordingT) errCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.errors)
}

func mustPanic(t *testing.T, want string, fn func()) {
	t.Helper()
	defer func() {
		t.Helper()
		r := recover()
		if r == nil {
			t.Fatalf("expected panic containing %q", want)
		}
		if !strings.Contains(fmt.Sprint(r), want) {
			t.Fatalf("expected panic containing %q, got %v", want, r)
		}
	}()
	fn()
}

func TestRunOneSkipsWithoutBuilding(t *testing.T) {
	rt := &recordingT{}
	built := false
	build := func(context.Context, *Env, overrides) func() {
		built = true
		return func() {}
	}
	runOneWith(rt, scheduledTest{Spec: Spec{Name: "X"}, SkipReason: "nope"}, build)
	if !rt.skipped {
		t.Error("expected Skip on a skip-reason item")
	}
	if built {
		t.Error("build must not run for a skipped item")
	}
}

func TestRunOneSuccessRunsHooksAndCleanup(t *testing.T) {
	rt := &recordingT{}
	cleanups, hooks := 0, 0
	item := scheduledTest{
		Spec:     Spec{Name: "X"},
		Scenario: func(*Env) {},
		Checks:   []checkFunc{func(*Env) error { hooks++; return nil }},
	}
	runOneWith(rt, item, func(context.Context, *Env, overrides) func() {
		return func() { cleanups++ }
	})
	if rt.errCount() != 0 {
		t.Errorf("unexpected errors: %v", rt.errors)
	}
	if hooks != 1 {
		t.Errorf("hooks ran %d times, want 1", hooks)
	}
	if cleanups != 1 {
		t.Errorf("cleanup ran %d times, want 1", cleanups)
	}
}

func TestRunOneScenarioPanicIsolated(t *testing.T) {
	rt := &recordingT{}
	cleanups, hooks := 0, 0
	item := scheduledTest{
		Spec:     Spec{Name: "X"},
		Scenario: func(*Env) { panic("scenario boom") },
		Checks:   []checkFunc{func(*Env) error { hooks++; return nil }},
	}
	runOneWith(rt, item, func(context.Context, *Env, overrides) func() {
		return func() { cleanups++ }
	})
	if rt.errCount() != 1 {
		t.Errorf("scenario panic should report 1 error, got %d: %v", rt.errCount(), rt.errors)
	}
	if hooks != 0 {
		t.Error("post-hooks must not run after a scenario panic")
	}
	if cleanups != 1 {
		t.Errorf("cleanup must still run after a scenario panic, got %d", cleanups)
	}
}

func TestRunOneBuildPanicIsolated(t *testing.T) {
	rt := &recordingT{}
	hooks := 0
	item := scheduledTest{
		Spec:     Spec{Name: "X"},
		Scenario: func(*Env) {},
		Checks:   []checkFunc{func(*Env) error { hooks++; return nil }},
	}
	runOneWith(rt, item, func(context.Context, *Env, overrides) func() {
		panic("build boom")
	})
	if rt.errCount() != 1 {
		t.Errorf("build panic should report 1 error, got %d: %v", rt.errCount(), rt.errors)
	}
	if hooks != 0 {
		t.Error("post-hooks must not run after a build panic")
	}
}

func TestRunOneBuildGoexitStillReturns(t *testing.T) {
	rt := &recordingT{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runOneWith(rt, scheduledTest{Spec: Spec{Name: "X"}, Scenario: func(*Env) {}}, func(context.Context, *Env, overrides) func() {
			runtime.Goexit()
			return nil
		})
	}()
	<-done
	if rt.errCount() != 0 {
		t.Errorf("unexpected errors: %v", rt.errors)
	}
}

func TestMatchScenarios(t *testing.T) {
	a := Scenario(func(*Env) {})
	b := Scenario(func(*Env) {})
	c := Scenario(func(*Env) {})
	items := []scheduledTest{
		{Spec: Spec{Name: "A"}, Scenario: a},
		{Spec: Spec{Name: "A[v=1]"}, Scenario: a},
		{Spec: Spec{Name: "B"}, Scenario: b},
	}
	matched, missing := matchScenarios(items, []Scenario{a, a, c})
	if len(matched) != 2 || matched[0].Spec.Name != "A" || matched[1].Spec.Name != "A[v=1]" {
		t.Fatalf("want both registrations of a exactly once, got %d matched", len(matched))
	}
	if len(missing) != 1 || missing[0] != reflect.ValueOf(c).Pointer() {
		t.Fatalf("want exactly the unregistered scenario missing, got %v", missing)
	}
}

func TestRunOneZeroTimeoutMeansNoDeadline(t *testing.T) {
	saved := *cli.testTimeout
	t.Cleanup(func() { *cli.testTimeout = saved })
	*cli.testTimeout = 0

	rt := &recordingT{}
	var hasDeadline bool
	item := scheduledTest{
		Spec: Spec{Name: "X"},
		Scenario: func(e *Env) {
			_, hasDeadline = e.Ctx.Deadline()
		},
	}
	runOneWith(rt, item, func(_ context.Context, _ *Env, _ overrides) func() {
		return func() {}
	})
	if hasDeadline {
		t.Error("zero default timeout must disable the deadline backstop")
	}
	if rt.errCount() != 0 {
		t.Errorf("unexpected errors: %v", rt.errors)
	}
}

func TestRunOneScenarioDeadlineReachesEnv(t *testing.T) {
	rt := &recordingT{}
	// The scenario blocks on its ctx; it can only unblock if Spec.Timeout
	// produced a ctx with a live deadline. A broken wiring (no deadline) hangs
	// here and trips the package -timeout — the very failure this guards.
	item := scheduledTest{
		Spec: Spec{Name: "X", Timeout: 30 * time.Millisecond},
		Scenario: func(e *Env) {
			<-e.Ctx.Done()
		},
	}
	runOneWith(rt, item, func(_ context.Context, _ *Env, _ overrides) func() {
		return func() {}
	})
	if rt.errCount() != 1 {
		t.Errorf("runner should report the expired scenario once, got %d: %v", rt.errCount(), rt.errors)
	}
}

func TestRunOneCancelsBeforeWait(t *testing.T) {
	rt := &recordingT{}
	exited := make(chan struct{})
	item := scheduledTest{
		Spec: Spec{Name: "X", Timeout: time.Minute},
		Scenario: func(e *Env) {
			e.Go(func() error {
				<-e.Ctx.Done()
				close(exited)
				return e.Ctx.Err()
			})
		},
	}
	done := make(chan struct{})
	go func() {
		runOneWith(rt, item, func(_ context.Context, _ *Env, _ overrides) func() {
			return func() {}
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second): //nolint:forbidigo // deadline for a hang
		t.Fatal("runOneWith did not return; cancel() likely not called before env.Wait()")
	}
	select {
	case <-exited:
	default:
		t.Error("env.Go goroutine did not observe ctx cancellation")
	}
	if rt.errCount() != 0 {
		t.Errorf("unexpected errors: %v", rt.errors)
	}
}

// TestRunOneAbortedRunCtxStopsWaitFast proves t.Context() reaches env.Wait: a cancelled
// run ctx aborts the wait (not riding envWaitTimeout) and reports an in-flight goroutine.
func TestRunOneAbortedRunCtxStopsWaitFast(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // whole run already aborting
	rt := &recordingT{ctx: ctx}

	release := make(chan struct{})
	defer close(release)
	item := scheduledTest{
		Spec: Spec{Name: "X", Timeout: time.Minute},
		Scenario: func(e *Env) {
			e.Go(func() error { <-release; return nil }) // ignores ctx, outlives a normal wait
		},
	}

	done := make(chan struct{})
	go func() {
		runOneWith(rt, item, func(_ context.Context, _ *Env, _ overrides) func() {
			return func() {}
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second): //nolint:forbidigo // deadline for a hang
		t.Fatal("runOneWith blocked on env.Wait; cancelled run ctx not wired through")
	}
	if rt.errCount() != 1 {
		t.Errorf("aborted wait with in-flight goroutine should report once, got %d: %v", rt.errCount(), rt.errors)
	}
}

func TestRunOneGroupFailureFailsFast(t *testing.T) {
	rt := &recordingT{}
	reachedWaitFor := false
	item := scheduledTest{
		Spec: Spec{Name: "X", Timeout: 5 * time.Second},
		Scenario: func(e *Env) {
			g := e.Group()
			g.Go(func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
			g.Go(func(context.Context) error { return errors.New("send failed") })
			g.Wait()

			// Prevents reintroduction of a bug that caused scenarios to hang waiting
			// for work that would never be performed.
			reachedWaitFor = true
			e.WaitFor("an outcome that can never happen", func() bool { return false })
		},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		runOneWith(rt, item, func(_ context.Context, _ *Env, _ overrides) func() {
			return func() {}
		})
	}()
	select {
	case <-done:
	case <-time.After(time.Second): //nolint:forbidigo // deadline for a hang
		t.Fatal("runOneWith did not return; the group failure used the scenario deadline")
	}

	if reachedWaitFor {
		t.Error("scenario continued past a failed Group.Wait")
	}
	if rt.errCount() != 1 {
		t.Errorf("group failure should report once, got %d: %v", rt.errCount(), rt.errors)
	}
	if rt.errCount() > 0 && !strings.Contains(rt.errors[0], "send failed") {
		t.Errorf("report must name the worker error, got %q", rt.errors[0])
	}
}

// TestRunOnePostHookSeesLiveCtx guards the LIFO teardown order: post-hooks must
// run before cancel(), since hooks poll on env.Ctx. A future reorder
// (cancel before hooks) would silently break them.
func TestRunOnePostHookSeesLiveCtx(t *testing.T) {
	rt := &recordingT{}
	hookRan := false
	var ctxErr error
	item := scheduledTest{
		Spec:     Spec{Name: "X", Timeout: time.Minute},
		Scenario: func(*Env) {},
		Checks: []checkFunc{func(e *Env) error {
			hookRan = true
			ctxErr = e.Ctx.Err()
			return nil
		}},
	}
	runOneWith(rt, item, func(_ context.Context, _ *Env, _ overrides) func() {
		return func() {}
	})
	if !hookRan {
		t.Fatal("post-hook did not run")
	}
	if ctxErr != nil {
		t.Errorf("post-hook saw cancelled ctx (%v); hooks must run before cancel", ctxErr)
	}
}

func TestRunOneTeardownPanicIsolated(t *testing.T) {
	rt := &recordingT{}
	item := scheduledTest{Spec: Spec{Name: "X"}, Scenario: func(*Env) {}}
	// cleanup panics (the "close of closed channel" class in node shutdown):
	// must be recovered, not crash the worker binary.
	runOneWith(rt, item, func(context.Context, *Env, overrides) func() {
		return func() { panic("close of closed channel") }
	})
	if rt.errCount() != 1 {
		t.Errorf("teardown panic should report 1 error, got %d: %v", rt.errCount(), rt.errors)
	}
}

func TestScenarioAssertionFailureCleansUp(t *testing.T) {
	rt := &recordingT{}
	cleanedUp := false
	hooks := 0
	item := scheduledTest{
		Spec:     Spec{Name: "X"},
		Scenario: func(e *Env) { e.Require(errors.New("boom")) },
		Checks:   []checkFunc{func(*Env) error { hooks++; return nil }},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runOneWith(rt, item, func(context.Context, *Env, overrides) func() {
			return func() { cleanedUp = true }
		})
	}()
	<-done
	if rt.errCount() != 1 {
		t.Fatalf("want exactly 1 recorded error from the failed assertion, got %d: %v", rt.errCount(), rt.errors)
	}
	if hooks != 0 {
		t.Fatal("post-hooks ran after a failed scenario")
	}
	if !cleanedUp {
		t.Fatal("cleanup skipped after a scenario assertion failure — nodes would leak")
	}
}

func TestPostHookGoexitStillCleansUp(t *testing.T) {
	rt := &recordingT{}
	cleanedUp := false
	item := scheduledTest{
		Spec:     Spec{Name: "X"},
		Scenario: func(*Env) {},
		Checks:   []checkFunc{func(*Env) error { runtime.Goexit(); return nil }},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runOneWith(rt, item, func(context.Context, *Env, overrides) func() {
			return func() { cleanedUp = true }
		})
	}()
	<-done
	if !cleanedUp {
		t.Fatal("cleanup skipped after a post-hook Goexit (t.Fatal) — nodes would leak")
	}
}

func TestPostHookErrorAndPanicIsolated(t *testing.T) {
	rt := &recordingT{}
	ran := 0
	item := scheduledTest{
		Spec:     Spec{Name: "X"},
		Scenario: func(*Env) {},
		Checks: []checkFunc{
			func(*Env) error { ran++; return errors.New("hook boom") },
			func(*Env) error { ran++; panic("hook panic") },
			func(*Env) error { ran++; return nil },
		},
	}
	runOneWith(rt, item, func(_ context.Context, _ *Env, _ overrides) func() {
		return func() {}
	})
	if ran != 3 {
		t.Fatalf("want all 3 hooks to run despite error and panic, got %d", ran)
	}
	if rt.errCount() != 2 {
		t.Fatalf("want 2 recorded failures (error + panic), got %d", rt.errCount())
	}
}

func TestChecksSkipAfterAScenarioGoroutineFails(t *testing.T) {
	rt := &recordingT{}
	ran := false
	item := scheduledTest{
		Spec: Spec{Name: "X", Timeout: time.Minute},
		Scenario: func(e *Env) {
			e.Go(func() error { return errors.New("worker failed") })
			<-e.Ctx.Done()
		},
		Checks: []checkFunc{func(*Env) error { ran = true; return nil }},
	}
	runOneWith(rt, item, nodesBuild(func() {}))
	if ran {
		t.Error("a check ran after a scenario goroutine failed the test")
	}
	if rt.errCount() != 1 {
		t.Errorf("want only the worker's failure, got %d: %v", rt.errCount(), rt.errors)
	}
}

func TestSetupsRunInOrderBeforeTheScenario(t *testing.T) {
	rt := &recordingT{}
	var order []string
	b := newBuilder()
	WithSetup(func(*Env) { order = append(order, "first setup") })(b)
	WithSetup(func(*Env) { order = append(order, "second setup") })(b)
	item := scheduledTest{
		Spec:     Spec{Name: "X"},
		Scenario: func(*Env) { order = append(order, "scenario") },
		Setups:   b.setups,
	}
	runOneWith(rt, item, nodesBuild(func() {}))
	if want := []string{"first setup", "second setup", "scenario"}; !slices.Equal(order, want) {
		t.Errorf("order %v, want %v", order, want)
	}
}

func TestFailedSetupSkipsTheScenarioAndChecks(t *testing.T) {
	rt := &recordingT{}
	ran := false
	b := newBuilder()
	WithSetup(func(e *Env) { e.Fail("setup") })(b)
	WithCheck(func(*Env) { ran = true })(b)
	item := scheduledTest{
		Spec:     Spec{Name: "X"},
		Scenario: func(*Env) { ran = true },
		Setups:   b.setups,
		Checks:   b.checks,
	}
	runIsolated(func() { runOneWith(rt, item, nodesBuild(func() {})) })
	if ran {
		t.Error("the scenario or a check ran after a failed setup")
	}
	if rt.errCount() != 1 {
		t.Errorf("want only the setup's failure, got %d: %v", rt.errCount(), rt.errors)
	}
}

func TestFailedCheckLeavesCtxLiveForTheNext(t *testing.T) {
	rt := &recordingT{}
	ran := false
	var ctxErr error
	item := scheduledTest{
		Spec:     Spec{Name: "X", Timeout: time.Minute},
		Scenario: func(*Env) {},
		Checks: []checkFunc{
			func(e *Env) error { e.Fail("first check"); return nil },
			func(e *Env) error { ran, ctxErr = true, e.Ctx.Err(); return nil },
		},
	}
	runOneWith(rt, item, nodesBuild(func() {}))
	if !ran {
		t.Fatal("the check after a failed one didn't run")
	}
	if ctxErr != nil {
		t.Errorf("the check after a failed one saw Ctx canceled: %v", ctxErr)
	}
	if rt.errCount() != 1 {
		t.Errorf("want only the first check's failure, got %d: %v", rt.errCount(), rt.errors)
	}
}

func TestPostHookCtxErrorSuppression(t *testing.T) {
	tb := &recordingT{}
	e := newEnv(tb, context.Background(), Spec{})
	e.cancel()
	runCheck(tb, e, func(*Env) error { return fmt.Errorf("validation head: %w", context.Canceled) })
	if tb.errCount() != 0 {
		t.Fatalf("canceled hook error on a cancelled env.Ctx must be suppressed, got %d", tb.errCount())
	}

	tb2 := &recordingT{}
	e2 := newEnv(tb2, context.Background(), Spec{})
	runCheck(tb2, e2, func(*Env) error { return fmt.Errorf("spurious: %w", context.Canceled) })
	if tb2.errCount() != 1 {
		t.Fatalf("canceled hook error on a live env.Ctx must be reported, got %d", tb2.errCount())
	}

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	tb3 := &recordingT{}
	e3 := newEnv(tb3, ctx, Spec{})
	runCheck(tb3, e3, func(*Env) error { return fmt.Errorf("stalled: %w", context.DeadlineExceeded) })
	if tb3.errCount() != 1 {
		t.Fatalf("deadline hook error must be reported, got %d", tb3.errCount())
	}
}

func shortTeardownTimeout(t *testing.T) {
	savedTimeout, savedStage, savedAbandoned := teardownTimeout, teardownStage, teardownAbandoned.Load()
	teardownTimeout, teardownStage = 50*time.Millisecond, 50*time.Millisecond
	teardownAbandoned.Store(false)
	t.Cleanup(func() {
		teardownTimeout, teardownStage = savedTimeout, savedStage
		teardownAbandoned.Store(savedAbandoned)
		followerExecs.abandonedBy = ""
	})
	t.Setenv("NITRO_TEST_HANG_DUMP_DIR", t.TempDir())
}

func hangInStop(release <-chan struct{}) { <-release }

// runHung runs spec with a cleanup that blocks until t ends.
func runHung(t *testing.T, spec Spec) *recordingT {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	rt := &recordingT{}
	runOneWith(rt, scheduledTest{Spec: spec, Scenario: func(*Env) {}}, func(_ context.Context, _ *Env, _ overrides) func() {
		return func() { hangInStop(release) }
	})
	return rt
}

func TestRunOneHungCleanupFailsOnlyThatScenario(t *testing.T) {
	shortTeardownTimeout(t)
	start := time.Now()
	hung := runHung(t, Spec{Name: "Hung"})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("runOneWith took %v with a hung cleanup", elapsed)
	}
	if hung.errCount() != 1 {
		t.Fatalf("want 1 error from the hung teardown, got %d: %v", hung.errCount(), hung.errors)
	}
	if msg := hung.errors[0]; !strings.Contains(msg, `"Hung"`) || !strings.Contains(msg, "hangInStop") {
		t.Errorf("error must name the scenario and hold the stuck stack, got %q", msg)
	}
	if !teardownAbandoned.Load() {
		t.Error("a hung node teardown must keep RunTestMain from stopping the shared validation nodes")
	}

	next := &recordingT{}
	ran, cleaned := false, false
	runOneWith(next, scheduledTest{Spec: Spec{Name: "Next"}, Scenario: func(*Env) { ran = true }}, func(_ context.Context, _ *Env, _ overrides) func() {
		return func() { cleaned = true }
	})
	if !ran || !cleaned || next.errCount() != 0 {
		t.Errorf("next scenario: ran=%v cleaned=%v errors=%v", ran, cleaned, next.errors)
	}
}

func TestRunOneHungTeardownEndsWithItsStage(t *testing.T) {
	shortTeardownTimeout(t)
	teardownTimeout = time.Hour
	start := time.Now()
	hung := runHung(t, Spec{Name: "Hung", Timeout: 20 * time.Millisecond})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("runOneWith took %v with a hung cleanup", elapsed)
	}
	if hung.errCount() != 1 {
		t.Fatalf("want 1 error from the hung teardown, got %d: %v", hung.errCount(), hung.errors)
	}
}

func TestRunOneZeroTimeoutLeavesTeardownUnbounded(t *testing.T) {
	shortTeardownTimeout(t)
	saved := *cli.testTimeout
	t.Cleanup(func() { *cli.testTimeout = saved })
	*cli.testTimeout = 0

	rt := &recordingT{}
	cleaned := false
	runOneWith(rt, scheduledTest{Spec: Spec{Name: "X"}, Scenario: func(*Env) {}}, func(_ context.Context, _ *Env, _ overrides) func() {
		return func() {
			<-time.After(4 * teardownTimeout) //nolint:forbidigo // a teardown slower than the bound
			cleaned = true
		}
	})
	if !cleaned || rt.errCount() != 0 {
		t.Errorf("cleaned=%v errors=%v", cleaned, rt.errors)
	}
}

func TestRunOneLeakedFollowerExecFailsNextFast(t *testing.T) {
	shortTeardownTimeout(t)
	runHung(t, Spec{Name: "HungFollower", FollowerExec: "arb-reth"})

	next := &recordingT{}
	built := false
	runOneWith(next, scheduledTest{Spec: Spec{Name: "NextFollower", FollowerExec: "arb-reth"}, Scenario: func(*Env) {}}, func(_ context.Context, _ *Env, _ overrides) func() {
		built = true
		return func() {}
	})
	if built {
		t.Error("a follower-exec scenario built on a client an abandoned teardown still holds")
	}
	if next.errCount() != 1 || !strings.Contains(next.errors[0], "HungFollower") {
		t.Errorf("want 1 error naming the abandoned scenario, got %v", next.errors)
	}
}

// runL2Stop runs a scenario that calls Stop on an l2 stopping through stop, in
// its own goroutine because a failed Stop Goexits.
func runL2Stop(rt *recordingT, spec Spec, stop func()) (returned, tornDown bool) {
	scenario := func(e *Env) {
		e.L2.Stop()
		returned = true
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runOneWith(rt, scheduledTest{Spec: spec, Scenario: scenario}, l2Build(stop, func() { tornDown = true }))
	}()
	<-done
	return returned, tornDown
}

// l2Build builds an env whose l2 stops through stop, and calls onTeardown after
// tearing the l2 down.
func l2Build(stop, onTeardown func()) buildFunc {
	return func(_ context.Context, e *Env, _ overrides) func() {
		e.L2 = &L2Handle{ChainHandle: ChainHandle{e: e, name: "l2"}, stop: stop}
		return func() { e.L2.stopNode(); onTeardown() }
	}
}

func TestRunOneHungStopFailsOnlyThatScenario(t *testing.T) {
	shortTeardownTimeout(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	rt := &recordingT{}
	start := time.Now()
	returned, tornDown := runL2Stop(rt, Spec{Name: "HungStop", FollowerExec: "arb-reth"}, func() { hangInStop(release) })
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("runOneWith took %v with a hung Stop", elapsed)
	}
	if returned {
		t.Error("Stop returned after its bound, so Restart would boot over the hung node")
	}
	if !tornDown {
		t.Error("teardown skipped the other nodes after a hung Stop")
	}
	if rt.errCount() != 1 || !strings.Contains(rt.errors[0], `l2.Stop in "HungStop"`) || !strings.Contains(rt.errors[0], "hangInStop") {
		t.Errorf("want 1 error naming the Stop and holding its stack, got %v", rt.errors)
	}
	if followerExecs.abandonedBy != "HungStop" {
		t.Errorf("external exec client still marked usable, abandonedBy=%q", followerExecs.abandonedBy)
	}
}

func TestRunOneHungStopAtTheDeadlineLeavesTeardownItsStage(t *testing.T) {
	shortTeardownTimeout(t)
	// The cleanup stage has to outlast the goroutine dump the abandoned Stop writes on a loaded runner.
	teardownTimeout, teardownStage = 10*time.Second, time.Second
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	rt := &recordingT{}
	spec := Spec{Name: "HungStop", Timeout: 100 * time.Millisecond}
	returned, tornDown := runL2Stop(rt, spec, func() { hangInStop(release) })
	if returned || !tornDown {
		t.Errorf("returned=%v tornDown=%v, want the Stop abandoned and the rest torn down", returned, tornDown)
	}
	if rt.errCount() != 1 || !strings.Contains(rt.errors[0], `l2.Stop in "HungStop"`) {
		t.Fatalf("want 1 error from the hung Stop, got %v", rt.errors)
	}
	if _, after, found := strings.Cut(rt.errors[0], "did not finish within "); found {
		bound, _, _ := strings.Cut(after, " ")
		if d, err := time.ParseDuration(bound); err != nil || d > spec.Timeout {
			t.Errorf("hung Stop bound %q, want it to end at the %v deadline", bound, spec.Timeout)
		}
	}
}

func TestRunOneTeardownAfterItsStageEndedReportsNoTimeLeft(t *testing.T) {
	shortTeardownTimeout(t)
	teardownStage = 10 * time.Millisecond
	rt := &recordingT{}
	item := scheduledTest{Spec: Spec{Name: "Late", Timeout: 10 * time.Millisecond}, Scenario: func(*Env) {
		<-time.After(teardownMargin() + 100*time.Millisecond) //nolint:forbidigo // a scenario that ignores ctx past every stage
	}}
	runOneWith(rt, item, nodesBuild(func() {}))
	if rt.errCount() != 2 || !strings.Contains(rt.errors[1], `teardown for "Late" started after its stage ended`) {
		t.Errorf("want the deadline error, then one naming the teardown that had no time, got %v", rt.errors)
	}
}

func TestRunOneStopInEnvCleanupGetsTheCleanupStage(t *testing.T) {
	shortTeardownTimeout(t)
	teardownTimeout, teardownStage = time.Hour, 250*time.Millisecond
	rt := &recordingT{}
	stopped, tornDown := false, false
	item := scheduledTest{Spec: Spec{Name: "StopInCleanup", Timeout: 50 * time.Millisecond}, Scenario: func(e *Env) {
		e.Cleanup(func() {
			<-e.Ctx.Done()
			<-time.After(teardownStage / 2) //nolint:forbidigo // past the scenario stage's end
			e.L2.Stop()
			stopped = true
		})
	}}
	quickStop := func() {}
	runOneWith(rt, item, l2Build(quickStop, func() { tornDown = true }))
	if !stopped || !tornDown || rt.errCount() != 0 {
		t.Errorf("stopped=%v tornDown=%v errors=%v, want the Stop to finish in the cleanup stage", stopped, tornDown, rt.errors)
	}
}

func TestRunOnePanickedStopEndsTheScenario(t *testing.T) {
	shortTeardownTimeout(t)
	rt := &recordingT{}
	returned, tornDown := runL2Stop(rt, Spec{Name: "PanickedStop", FollowerExec: "arb-reth"}, func() { panic("boom") })
	if returned {
		t.Error("Stop returned after its stop panicked, so Restart would boot over a half-stopped node")
	}
	if !tornDown {
		t.Error("teardown skipped the other nodes after a panicked Stop")
	}
	if rt.errCount() != 1 || !strings.Contains(rt.errors[0], "boom") {
		t.Errorf("want 1 error holding the panic, got %v", rt.errors)
	}
	if followerExecs.abandonedBy != "PanickedStop" {
		t.Errorf("external exec client still marked usable after a half-run Stop, abandonedBy=%q", followerExecs.abandonedBy)
	}
}

func TestBoundedStopAfterTeardownDropsItsFailure(t *testing.T) {
	tb := &recordingT{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	e := &Env{t: tb, Ctx: ctx}
	e.wait(context.Background())

	reached := false
	runIsolated(func() {
		e.boundedStop("late stop", func() { panic("boom") })
		reached = true
	})

	if reached || tb.errCount() != 0 {
		t.Fatalf("a stop failing after teardown returned = %v and reported %v, want neither", reached, tb.errors)
	}
}

func TestRunOneHungRestartRollbackAbandonsAtTeardown(t *testing.T) {
	shortTeardownTimeout(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	rt := &recordingT{}
	abandonedMidScenario := true
	scenario := func(e *Env) {
		func() {
			rb := rollbackGuard{e: e}
			defer rb.run()
			rb.stage(func() { hangInStop(release) })
		}()
		e.asyncMu.Lock()
		abandonedMidScenario = e.abandoned
		e.asyncMu.Unlock()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		item := scheduledTest{Spec: Spec{Name: "HungRestartRollback", FollowerExec: "arb-reth"}, Scenario: scenario}
		runOneWith(rt, item, func(_ context.Context, _ *Env, _ overrides) func() {
			return func() {}
		})
	}()
	<-done
	if abandonedMidScenario {
		t.Error("a hung Restart rollback abandoned the env before its cleanups ran")
	}
	if followerExecs.abandonedBy != "HungRestartRollback" {
		t.Errorf("external exec client still marked usable, abandonedBy=%q", followerExecs.abandonedBy)
	}
}

func TestRunOneHungRollbackFailsOnlyThatScenario(t *testing.T) {
	shortTeardownTimeout(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	rt := &recordingT{}
	var env *Env
	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		item := scheduledTest{Spec: Spec{Name: "HungRollback", FollowerExec: "arb-reth"}, Scenario: func(*Env) {}}
		runOneWith(rt, item, func(_ context.Context, e *Env, _ overrides) func() {
			env = e
			rb := rollbackGuard{e: e}
			defer rb.run()
			rb.stage(func() { hangInStop(release) })
			rt.FailNow()
			return func() {}
		})
	}()
	<-done
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("runOneWith took %v with a hung rollback", elapsed)
	}
	if rt.errCount() != 1 || !strings.Contains(rt.errors[0], `build rollback for "HungRollback"`) || !strings.Contains(rt.errors[0], "hangInStop") {
		t.Errorf("want 1 error naming the rollback and holding its stack, got %v", rt.errors)
	}
	if !env.abandoned {
		t.Error("a late fatal from the leaked node would fail a finished test")
	}
	if followerExecs.abandonedBy != "HungRollback" {
		t.Errorf("external exec client still marked usable, abandonedBy=%q", followerExecs.abandonedBy)
	}
}

func TestRunOneZeroTimeoutLeavesStopUnbounded(t *testing.T) {
	shortTeardownTimeout(t)
	saved := *cli.testTimeout
	t.Cleanup(func() { *cli.testTimeout = saved })
	*cli.testTimeout = 0

	rt := &recordingT{}
	slowStop := func() {
		<-time.After(4 * teardownTimeout) //nolint:forbidigo // a Stop slower than the bound
	}
	returned, _ := runL2Stop(rt, Spec{Name: "X"}, slowStop)
	if !returned || rt.errCount() != 0 {
		t.Errorf("returned=%v errors=%v", returned, rt.errors)
	}
}

func nodesBuild(stopNodes func()) buildFunc {
	return func(ctx context.Context, env *Env, ov overrides) func() {
		env.startPreBuilds(ctx, ov, nil)
		return stopNodes
	}
}

func TestEnvCleanupRunsInReverseBeforeTeardown(t *testing.T) {
	rt := &recordingT{}
	var order []string
	item := scheduledTest{
		Spec: Spec{Name: "X", Timeout: time.Minute},
		Scenario: func(e *Env) {
			for _, name := range []string{"first", "second", "third"} {
				e.Cleanup(func() {
					order = append(order, name)
					if e.Ctx.Err() != nil {
						order = append(order, "ctx canceled")
					}
				})
			}
		},
		Checks: []checkFunc{func(*Env) error { order = append(order, "post-hook"); return nil }},
	}
	runOneWith(rt, item, nodesBuild(func() { order = append(order, "nodes") }))
	want := []string{"post-hook", "third", "second", "first", "nodes"}
	if !slices.Equal(order, want) {
		t.Errorf("teardown order %v, want %v", order, want)
	}
	if rt.errCount() != 0 {
		t.Errorf("unexpected errors: %v", rt.errors)
	}
}

func TestEnvCleanupRunsAfterScenarioFailure(t *testing.T) {
	rt := &recordingT{}
	var order []string
	item := scheduledTest{
		Spec: Spec{Name: "X"},
		Scenario: func(e *Env) {
			e.Cleanup(func() { order = append(order, "cleanup") })
			e.Require(errors.New("boom"))
		},
		Checks: []checkFunc{func(*Env) error { order = append(order, "post-hook"); return nil }},
	}
	runIsolated(func() {
		runOneWith(rt, item, nodesBuild(func() { order = append(order, "nodes") }))
	})
	want := []string{"cleanup", "nodes"}
	if !slices.Equal(order, want) {
		t.Errorf("teardown order %v, want %v", order, want)
	}
	if rt.errCount() != 1 {
		t.Errorf("want only the scenario's failure, got %d: %v", rt.errCount(), rt.errors)
	}
}

func TestEnvCleanupFailuresStillRunTheRest(t *testing.T) {
	rt := &recordingT{}
	var order []string
	item := scheduledTest{
		Spec: Spec{Name: "X"},
		Scenario: func(e *Env) {
			e.Cleanup(func() { order = append(order, "ok") })
			e.Cleanup(func() { order = append(order, "require"); e.Require(errors.New("first")) })
			e.Cleanup(func() { order = append(order, "panic"); panic("cleanup boom") })
			e.Cleanup(func() { order = append(order, "require again"); e.Require(errors.New("second")) })
		},
	}
	runIsolated(func() {
		runOneWith(rt, item, nodesBuild(func() { order = append(order, "nodes") }))
	})
	want := []string{"require again", "panic", "require", "ok", "nodes"}
	if !slices.Equal(order, want) {
		t.Errorf("teardown order %v, want %v", order, want)
	}
	if rt.errCount() != 3 {
		t.Errorf("want one error per failed cleanup, got %d: %v", rt.errCount(), rt.errors)
	}
}

func TestEnvCleanupRegisteredByGoroutineAndCleanup(t *testing.T) {
	rt := &recordingT{}
	var order []string
	item := scheduledTest{
		Spec: Spec{Name: "X", Timeout: time.Minute},
		Scenario: func(e *Env) {
			registered := make(chan struct{})
			e.Go(func() error {
				e.Cleanup(func() { order = append(order, "from env.Go") })
				close(registered)
				<-e.Ctx.Done()
				return nil
			})
			<-registered
			e.Cleanup(func() {
				order = append(order, "outer")
				e.Cleanup(func() { order = append(order, "nested") })
			})
		},
	}
	runOneWith(rt, item, nodesBuild(func() { order = append(order, "nodes") }))
	want := []string{"outer", "nested", "from env.Go", "nodes"}
	if !slices.Equal(order, want) {
		t.Errorf("teardown order %v, want %v", order, want)
	}
	if rt.errCount() != 0 {
		t.Errorf("unexpected errors: %v", rt.errors)
	}
}

func TestEnvCleanupRegisteredAfterCleanupsRanRunsAtOnce(t *testing.T) {
	rt := &recordingT{}
	ran := false
	item := scheduledTest{
		Spec: Spec{Name: "X", Timeout: time.Minute},
		Scenario: func(e *Env) {
			e.Go(func() error {
				<-e.Ctx.Done()
				e.Cleanup(func() { ran = true })
				return nil
			})
		},
	}
	runOneWith(rt, item, nodesBuild(func() {}))
	if !ran {
		t.Error("a cleanup registered after the cleanups ran never ran")
	}
	if rt.errCount() != 0 {
		t.Errorf("unexpected errors: %v", rt.errors)
	}
}

func TestEnvCleanupFailureCancelsCtx(t *testing.T) {
	failures := map[string]func(*Env){
		"assertion": func(e *Env) { e.Require(errors.New("boom")) },
		"panic":     func(*Env) { panic("boom") },
	}
	for name, fail := range failures {
		t.Run(name, func(t *testing.T) {
			rt := &recordingT{}
			var laterCtxErr error
			item := scheduledTest{
				Spec: Spec{Name: "X", Timeout: time.Minute},
				Scenario: func(e *Env) {
					e.Cleanup(func() { laterCtxErr = e.Ctx.Err() })
					e.Cleanup(func() { fail(e) })
				},
			}
			runIsolated(func() { runOneWith(rt, item, nodesBuild(func() {})) })
			if laterCtxErr == nil {
				t.Error("the cleanup after a failed one saw a live Ctx")
			}
			if rt.errCount() != 1 {
				t.Errorf("want only the cleanup's failure, got %d: %v", rt.errCount(), rt.errors)
			}
		})
	}
}

func TestRunOneHungEnvCleanupLeavesNodesRunning(t *testing.T) {
	shortTeardownTimeout(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	rt := &recordingT{}
	nodesStopped := false
	item := scheduledTest{
		Spec:     Spec{Name: "HungCleanup", FollowerExec: "arb-reth", Timeout: 20 * teardownTimeout},
		Scenario: func(e *Env) { e.Cleanup(func() { hangInStop(release) }) },
	}
	runOneWith(rt, item, nodesBuild(func() { nodesStopped = true }))
	if nodesStopped {
		t.Error("node teardown ran while an abandoned env.Cleanup could still use the nodes")
	}
	if rt.errCount() != 1 || !strings.Contains(rt.errors[0], "hangInStop") {
		t.Errorf("want 1 error holding the stuck stack, got %v", rt.errors)
	}
	if followerExecs.abandonedBy != "HungCleanup" {
		t.Errorf("external exec client abandoned by %q, want HungCleanup", followerExecs.abandonedBy)
	}
	if !teardownAbandoned.Load() {
		t.Error("a hung env.Cleanup must keep RunTestMain from stopping the shared validation nodes")
	}
}

func TestRunOneAbandonedEnvCleanupPanicSkipsFinishedTest(t *testing.T) {
	shortTeardownTimeout(t)
	release := make(chan struct{})
	done := make(chan struct{})
	rt := &recordingT{}
	item := scheduledTest{
		Spec: Spec{Name: "HungCleanup", Timeout: 20 * teardownTimeout},
		Scenario: func(e *Env) {
			e.Cleanup(func() { close(done) })
			e.Cleanup(func() { panic("boom") })
			e.Cleanup(func() { hangInStop(release) })
		},
	}
	runOneWith(rt, item, nodesBuild(func() {}))
	close(release)
	<-done
	if rt.errCount() != 1 || !strings.Contains(rt.errors[0], "hangInStop") {
		t.Errorf("want only the hang's error, got %v", rt.errors)
	}
}

func TestRunOneZeroTimeoutLeavesEnvCleanupUnbounded(t *testing.T) {
	shortTeardownTimeout(t)
	saved := *cli.testTimeout
	t.Cleanup(func() { *cli.testTimeout = saved })
	*cli.testTimeout = 0

	rt := &recordingT{}
	var order []string
	item := scheduledTest{
		Spec: Spec{Name: "X"},
		Scenario: func(e *Env) {
			e.Cleanup(func() {
				<-time.After(4 * teardownTimeout) //nolint:forbidigo // a cleanup slower than the bound
				order = append(order, "cleanup")
			})
		},
	}
	runOneWith(rt, item, nodesBuild(func() { order = append(order, "nodes") }))
	if want := []string{"cleanup", "nodes"}; !slices.Equal(order, want) || rt.errCount() != 0 {
		t.Errorf("teardown order %v, want %v; errors %v", order, want, rt.errors)
	}
}

func TestRunOneEnvCleanupWaitingOnCtxIsNotAbandoned(t *testing.T) {
	shortTeardownTimeout(t)
	// A loaded -race runner can take over 50ms to run the cleanup the deadline frees.
	teardownStage = 250 * time.Millisecond
	rt := &recordingT{}
	nodesStopped := false
	item := scheduledTest{
		Spec:     Spec{Name: "X", Timeout: 4 * teardownStage},
		Scenario: func(e *Env) { e.Cleanup(func() { <-e.Ctx.Done() }) },
	}
	runOneWith(rt, item, nodesBuild(func() { nodesStopped = true }))
	if !nodesStopped || rt.errCount() != 0 {
		t.Errorf("nodesStopped=%v errors=%v", nodesStopped, rt.errors)
	}
}

func TestRunOneRejectsWithTimeoutPastGoTestTimeout(t *testing.T) {
	saved := goTestTimeout
	defer func() { goTestTimeout = saved }()
	for _, tc := range []struct {
		name    string
		limit   time.Duration
		timeout time.Duration
		wantErr bool
	}{
		{"reaches -timeout", time.Hour, time.Hour - teardownMargin(), true},
		{"under -timeout", time.Hour, time.Hour - teardownMargin() - time.Second, false},
		{"no -timeout", 0, time.Hour, false},
		{"no WithTimeout", time.Minute, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			goTestTimeout = func() time.Duration { return tc.limit }
			rt := &recordingT{}
			built := false
			item := scheduledTest{Spec: Spec{Name: "X", Timeout: tc.timeout}, Scenario: func(*Env) {}}
			runOneWith(rt, item, func(context.Context, *Env, overrides) func() {
				built = true
				return func() {}
			})
			if gotErr := rt.errCount() > 0; gotErr != tc.wantErr {
				t.Errorf("failed = %v, want %v (errors: %v)", gotErr, tc.wantErr, rt.errors)
			}
			if built == tc.wantErr {
				t.Errorf("built = %v, want %v", built, !tc.wantErr)
			}
		})
	}
}

func TestRunOneRunsBuildCleanupsAfterAFailedBuild(t *testing.T) {
	rt := &recordingT{}
	cleaned := false
	runIsolated(func() {
		runOneWith(rt, scheduledTest{Spec: Spec{Name: "FailedBuild"}, Scenario: func(*Env) {}}, func(_ context.Context, e *Env, _ overrides) func() {
			e.Cleanup(func() { cleaned = true })
			rt.FailNow()
			return func() {}
		})
	})
	if !cleaned {
		t.Fatal("a cleanup registered during a build that then failed never ran")
	}
}

func TestRunOneBuildFailingPastTheCleanupStageLeaksNothing(t *testing.T) {
	shortTeardownTimeout(t)
	teardownTimeout, teardownStage = time.Hour, 250*time.Millisecond
	rt := &recordingT{}
	cleaned := false
	spec := Spec{Name: "LateFailedBuild", Timeout: 10 * time.Millisecond, FollowerExec: "arb-reth"}
	runIsolated(func() {
		runOneWith(rt, scheduledTest{Spec: spec, Scenario: func(*Env) {}}, func(ctx context.Context, e *Env, _ overrides) func() {
			deadline, _ := ctx.Deadline()
			<-time.After(time.Until(stageEnd(deadline, cleanupStage)) + teardownStage/2) //nolint:forbidigo // a build that ignores ctx past the cleanup stage
			e.Cleanup(func() { cleaned = true })
			rt.Fatalf("build failed")
			return func() {}
		})
	})
	if !cleaned {
		t.Error("the build-time cleanup never ran")
	}
	if rt.errCount() != 1 {
		t.Errorf("want only the build's error, got %v", rt.errors)
	}
	if teardownAbandoned.Load() || followerExecs.abandonedBy != "" {
		t.Errorf("a failed build that started no nodes abandoned its teardown, abandonedBy=%q", followerExecs.abandonedBy)
	}
}

func TestRunOneStopsBuildTimeCleanupsAfterTheNodes(t *testing.T) {
	rt := &recordingT{}
	var order []string
	scenario := func(e *Env) { e.Cleanup(func() { order = append(order, "scenario cleanup") }) }
	runOneWith(rt, scheduledTest{Spec: Spec{Name: "Order"}, Scenario: scenario}, func(_ context.Context, e *Env, _ overrides) func() {
		e.Cleanup(func() { order = append(order, "build cleanup") })
		return func() { order = append(order, "nodes") }
	})
	if want := []string{"scenario cleanup", "nodes", "build cleanup"}; !slices.Equal(order, want) {
		t.Fatalf("order %v, want %v", order, want)
	}
	if rt.errCount() != 0 {
		t.Errorf("unexpected errors: %v", rt.errors)
	}
}

func TestRunPackageRunsOnlyItsPackage(t *testing.T) {
	items := []scheduledTest{
		{Spec: Spec{Name: "Mine"}, pkgPath: "example.com/a"},
		{Spec: Spec{Name: "Other"}, pkgPath: "example.com/b"},
		{Spec: Spec{Name: "MineToo"}, pkgPath: "example.com/a"},
	}
	var ran []string
	t.Run("pkg", func(t *testing.T) {
		runPackage(t, "example.com/a", items, func(t *testing.T, item scheduledTest) {
			ran = append(ran, t.Name())
		})
	})
	want := []string{"TestRunPackageRunsOnlyItsPackage/pkg/Mine", "TestRunPackageRunsOnlyItsPackage/pkg/MineToo"}
	if !slices.Equal(ran, want) {
		t.Fatalf("ran %v, want %v", ran, want)
	}
}
