// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/offchainlabs/nitro/util/testhelpers"
)

// defaultTestTimeout is the per-scenario wall-clock backstop when no
// override is given.
const defaultTestTimeout = 10 * time.Minute

// teardownTimeout bounds node teardown and how long env.Cleanup runs past the
// scenario deadline. A hang fails its own scenario, not every one still running
// at go test's -timeout.
var teardownTimeout = 2 * time.Minute

// teardownMargin is the most teardown can add past the scenario deadline, because
// the env.Cleanup bound, env.wait, and the node teardown bound run in sequence.
func teardownMargin() time.Duration { return 2*teardownTimeout + envWaitTimeout }

// goTestTimeout returns go test's -timeout, or 0 when there is none. Tests
// replace it rather than set the real flag.
var goTestTimeout = testhelpers.TestTimeout

var teardownAbandoned atomic.Bool

// Run is the framework entry point: it schedules the registered tests and
// runs them through the weighted worker pool. Call it
// from a single test in a package that blank-imports the test subpackages.
//
// Run is the sole concurrency authority — workers call t.Parallel(), scenarios
// never do. Names appear as TestRunner/worker-N/Foo[/matrix-suffix]; a single
// scheduled test collapses to TestRunner/Foo.
func Run(t *testing.T) {
	sp := parseCLI()
	items := schedule(sp)

	if len(items) == 0 {
		t.Skip("no work scheduled (registry empty or filtered out)")
	}

	if isDryRun() {
		printDryRun(items)
		t.Skip("dry run: no tests executed")
	}

	if sp.FollowerExec != "" {
		mustHaveFollowerExecBinary(t, sp.FollowerExec)
	}

	skipped := scheduleStats(items)
	t.Logf("scheduled %d test runs (%d skipped)", len(items)-skipped, skipped)

	base := baseCapacity()
	capacity := poolCapacity(base, items)
	if capacity > base {
		t.Logf("systest: capacity %d raised to %d to fit the heaviest scheduled test", base, capacity)
	}
	runPool(t, capacity, items, runOne)
}

// RunTestMain is the shared TestMain body.
func RunTestMain(m *testing.M) {
	testhelpers.InitDefaultTestLog()
	installLogRouter()
	testhelpers.StartHangDump()
	code := m.Run()
	// Stopping the shared validation nodes could hang the exit while an
	// abandoned teardown's validator still uses one.
	if teardownAbandoned.Load() {
		log.Print("systest: a teardown was abandoned; leaving the shared validation nodes running")
	} else {
		validators.shutdown()
	}
	followerExecs.shutdown()
	os.Exit(code)
}

// RunPackage runs every test the calling package registered, one subtest per run, in sequence, with
// each test's own options. It's a suite's IDE entry point, so it ignores the -systest.* flags and
// skips when CI is set.
func RunPackage(t *testing.T) {
	if os.Getenv("CI") != "" {
		t.Skip("IDE entry point: covered by TestRunner on CI")
	}
	sp := scheduleParams{AllCategories: true, DefaultStateScheme: envDefaultScheme()}
	runPackage(t, callerPackage(), schedule(sp), runOne)
}

func runPackage(t *testing.T, pkgPath string, items []scheduledTest, run func(*testing.T, scheduledTest)) {
	ran := false
	for _, item := range items {
		if item.pkgPath != pkgPath {
			continue
		}
		ran = true
		t.Run(item.Spec.Name, func(t *testing.T) { run(t, item) })
	}
	if !ran {
		t.Errorf("systest: package %s registered no tests", pkgPath)
	}
}

// RunScenario runs every registration of scenario — each Named/matrix variant
// the func was registered under, with its own options.
func RunScenario(t *testing.T, scenario Scenario) {
	RunScenarios(t, []Scenario{scenario})
}

// RunScenarios is the IDE entry point: it schedules the registered tests through
// the same schedule the runner uses, then runs those matching the given
// scenario funcs. Filters, pins, and category gating are ignored; registered
// options (matrix, WithValidation, …) are honored; dedupes by func.
func RunScenarios(t *testing.T, scenarios []Scenario) {
	if os.Getenv("CI") != "" {
		t.Skip("IDE wrapper: covered by TestRunner on CI")
	}
	sp := scheduleParams{AllCategories: true, DefaultStateScheme: envDefaultScheme()}
	matched, missing := matchScenarios(schedule(sp), scenarios)
	for _, item := range matched {
		t.Run(item.Spec.Name, func(t *testing.T) { runOne(t, item) })
	}
	for _, p := range missing {
		t.Errorf("systest: scenario %s not registered", runtime.FuncForPC(p).Name())
	}
}

func matchScenarios(items []scheduledTest, scenarios []Scenario) (matched []scheduledTest, missing []uintptr) {
	want := map[uintptr]bool{}
	for _, s := range scenarios {
		want[reflect.ValueOf(s).Pointer()] = true
	}
	ran := map[uintptr]bool{}
	for _, item := range items {
		p := reflect.ValueOf(item.Scenario).Pointer()
		if !want[p] {
			continue
		}
		ran[p] = true
		matched = append(matched, item)
	}
	for _, s := range scenarios {
		p := reflect.ValueOf(s).Pointer()
		if !ran[p] {
			missing = append(missing, p)
		}
	}
	return matched, missing
}

func scheduleStats(items []scheduledTest) (skipped int) {
	for _, it := range items {
		if it.SkipReason != "" {
			skipped++
		}
	}
	return skipped
}

// poolCapacity floors base to the heaviest scheduled weight to avoid deadlock.
func poolCapacity(base int, items []scheduledTest) int {
	return max(base, int(maxWeight(items)))
}

// buildFunc constructs the node layout for a spec. buildNode in production; a stub
// in unit tests so runOneWith's teardown/recover logic is exercisable without
// spinning a real node.
type buildFunc func(context.Context, Spec, overrides) (*Env, func())

func runOne(t *testing.T, item scheduledTest) {
	runOneWith(t, item, func(ctx context.Context, spec Spec, ov overrides) (*Env, func()) {
		return buildNode(t, ctx, spec, ov)
	})
}

func runOneWith(t testing.TB, item scheduledTest, build buildFunc) {
	t.Helper()

	if item.SkipReason != "" {
		t.Skip(item.SkipReason)
		return
	}
	if limit := goTestTimeout(); item.Spec.Timeout > 0 && limit > 0 && item.Spec.Timeout+teardownMargin() >= limit {
		t.Errorf("scenario %q: WithTimeout(%v) plus the %v teardown margin reaches go test's -timeout of %v, so a hang would end the whole binary. Lower WithTimeout or raise -timeout",
			item.Spec.Name, item.Spec.Timeout, teardownMargin(), limit)
		return
	}

	// Serialize on the shared external exec client before the scenario clock starts.
	if item.Spec.FollowerExec != "" {
		followerExecs.mu.Lock()
		defer followerExecs.mu.Unlock()
		if followerExecs.abandonedBy != "" {
			t.Errorf("systest: external exec client unusable: %q's teardown was abandoned while holding it", followerExecs.abandonedBy)
			return
		}
	}

	// Backstop for ctx-aware hangs in build/scenario: fail this one item at its
	// deadline instead of riding the package -timeout; non-ctx-aware calls stay
	// unbounded. Spec.Timeout overrides the default; a zero default disables the
	// backstop and the teardown bound.
	timeout := testTimeout()
	if item.Spec.Timeout > 0 {
		timeout = item.Spec.Timeout
	}

	runCtx := t.Context()
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(runCtx, timeout)
	} else {
		ctx, cancel = context.WithCancel(runCtx)
	}
	// satisfies vet's lostcancel even if buildNode t.Fatalfs; the inner defer
	// also calls cancel before env.wait so ctx-aware goroutines exit promptly.
	defer cancel()

	// Registered before the teardown defers so the capture outlives node shutdown.
	var logs *logCapture
	if item.Spec.LogCapture.IsSome() {
		var err error
		if logs, err = startLogCapture(item.Spec.LogCapture.Unwrap()); err != nil {
			t.Fatalf("scenario %q: %v", item.Spec.Name, err)
		}
		defer stopLogCapture(logs)
	}

	var (
		env        *Env
		cleanup    = func() {}
		scenarioOk bool
		abandoned  bool
	)
	stop := func(bound time.Duration, fn func()) bool {
		if timeout <= 0 {
			fn()
			return true
		}
		return stopWithin(t, item.Spec.Name, bound, fn)
	}
	// Teardown defers, registered before buildNode so a construction panic fails
	// only this test, not the worker binary. LIFO: scenario-recover -> post-hooks
	// (ctx live unless a failure cancelled it) -> env.Cleanup functions ->
	// cancel/env.wait/node cleanup; node cleanup runs last so a post-hook or
	// env.Cleanup Goexit (fatal sugar) can't skip node teardown. Only a hung
	// env.Cleanup skips it. Pre-build servers stop later still, in t.Cleanup,
	// so they outlive the nodes unless teardown was abandoned.
	defer func() {
		defer recoverAndReport(t, "teardown for %q", item.Spec.Name)
		cancel()
		if env != nil {
			env.wait(runCtx)
		}
		// The nodes stay up after an abandoned env.Cleanup, which may still use them.
		if !abandoned {
			abandoned = !stop(teardownTimeout, cleanup)
		}
		if !abandoned {
			return
		}
		if env != nil {
			env.abandon()
		}
		if item.Spec.FollowerExec != "" {
			// followerExecs.mu is still held, because its Unlock was deferred first.
			followerExecs.abandonedBy = item.Spec.Name
		}
	}()
	defer func() {
		if env == nil {
			return
		}
		// A cleanup waiting on a live Ctx is never abandoned.
		bound := teardownTimeout
		if dl, ok := ctx.Deadline(); ok {
			bound += max(0, time.Until(dl))
		}
		abandoned = !stop(bound, env.runCleanups)
	}()
	defer func() {
		defer recoverAndReport(t, "post-hooks for %q", item.Spec.Name)
		if scenarioOk {
			env.Spec = item.Spec
			for _, h := range item.PostHooks {
				runPostHook(t, env, h)
			}
		}
	}()
	defer recoverAndReport(t, "scenario %q", item.Spec.Name)

	env, cleanup = build(ctx, item.Spec, runPreBuilds(t, ctx, item.Spec, item.overrides))
	env.logs = logs
	item.Scenario(env)

	// A scenario that ignores ctx can return "passing" after its deadline; fail
	// it here rather than trusting every scenario to check.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Errorf("scenario %q: %v", item.Spec.Name, context.Cause(ctx))
		return
	}
	scenarioOk = true
}

// stopWithin reports whether cleanup returned within bound. A late
// cleanup keeps running, because a goroutine can't be stopped.
func stopWithin(t testing.TB, name string, bound time.Duration, cleanup func()) bool {
	gidCh := make(chan uint64, 1)
	// panicked carries the recovered panic and its stack, or "" for a clean return.
	panicked := make(chan string, 1)
	go func() {
		gidCh <- goroutineID()
		defer func() {
			if r := recover(); r != nil {
				panicked <- fmt.Sprintf("%v\n%s", r, debug.Stack())
				return
			}
			panicked <- ""
		}()
		cleanup()
	}()
	// Without the goroutine's ID, an abandoned teardown can't name its stack.
	gid := <-gidCh
	timer := time.NewTimer(bound) //nolint:forbidigo // bounds a teardown that may ignore every ctx
	defer timer.Stop()
	reportPanic := func(p string) {
		if p != "" {
			t.Errorf("teardown for %q panicked: %s", name, p)
		}
	}
	select {
	case p := <-panicked:
		reportPanic(p)
		return true
	case <-timer.C:
	}
	// A cleanup that returned as the timer fired could lose the random select.
	select {
	case p := <-panicked:
		reportPanic(p)
		return true
	default:
	}
	abandonedAt := time.Now()

	teardownAbandoned.Store(true)
	stacks, path, err := testhelpers.WriteGoroutineDump(fmt.Sprintf("teardown for %q still running after %v", name, bound))
	if err != nil {
		path = fmt.Sprintf("not written: %v", err)
	}
	t.Errorf("teardown for %q did not finish within %v and its nodes are leaked; full goroutine dump: %s\nstuck teardown goroutine:\n%s",
		name, bound, path, goroutineStack(stacks, gid))
	go func() {
		if p := <-panicked; p != "" {
			log.Printf("systest: %q: abandoned teardown panicked %v after the bound: %s", name, time.Since(abandonedAt), p)
		} else {
			log.Printf("systest: %q: abandoned teardown returned %v after the bound", name, time.Since(abandonedAt))
		}
	}()
	return false
}

func goroutineID() uint64 {
	buf := make([]byte, 64)
	// The first line is "goroutine <id> [running]:".
	fields := bytes.Fields(buf[:runtime.Stack(buf, false)])
	id, _ := strconv.ParseUint(string(fields[1]), 10, 64)
	return id
}

func goroutineStack(stacks []byte, id uint64) string {
	header := fmt.Appendf(nil, "goroutine %d [", id)
	for _, block := range bytes.Split(stacks, []byte("\n\n")) {
		if bytes.HasPrefix(block, header) {
			return string(block)
		}
	}
	return fmt.Sprintf("goroutine %d is not in the dump", id)
}

func runPostHook(t testing.TB, env *Env, h Hook) {
	defer recoverAndReport(t, "post-hook")
	if err := h(env); err != nil {
		if errors.Is(err, context.Canceled) && errors.Is(env.Ctx.Err(), context.Canceled) {
			t.Logf("post-hook suppressed (env.Ctx cancelled by an earlier failure): %v", err)
			return
		}
		t.Errorf("post-hook: %v", err)
	}
}

func recoverAndReport(t testing.TB, subject string, subjectArgs ...any) {
	if r := recover(); r != nil {
		msg := fmt.Sprintf(subject, subjectArgs...)
		t.Errorf("%s panicked: %v\n%s", msg, r, debug.Stack())
	}
}
