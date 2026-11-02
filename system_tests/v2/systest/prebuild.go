// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"log"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"

	arbtest "github.com/offchainlabs/nitro/system_tests"
)

// PreBuild is a resource a test starts before its L2 nodes build, such as a
// server whose address goes into node config. Register it with WithPreBuild.
type PreBuild[T any] struct {
	start func(*PreBuildEnv) T
}

// NewPreBuild returns a PreBuild whose start runs once per run, concurrently
// across matrix cells. start must not share mutable state between calls.
// Panics if start is nil.
//
// A pre-build is a resource the test owns and the scenario holds a handle to.
// A process that only one node needs starts in that node's Config hook instead.
func NewPreBuild[T any](start func(*PreBuildEnv) T) *PreBuild[T] {
	if start == nil {
		panic("systest: NewPreBuild start must be non-nil")
	}
	return &PreBuild[T]{start: start}
}

// Get returns what p's start returned for this run. Fails the scenario unless
// the test registered p with WithPreBuild.
func (p *PreBuild[T]) Get(env *Env) T {
	env.t.Helper()
	v, ok := env.preBuilt[p]
	env.True(ok, "pre-build not registered; the test needs WithPreBuild")
	r, _ := v.(T)
	return r
}

// PreBuildEnv is what a PreBuild's start gets. No L2 node exists yet.
type PreBuildEnv struct {
	// T fails the run. Its Cleanup functions run after the nodes stop, within
	// what is left of the node teardown bound, and a panic in one fails the run.
	T testing.TB
	// Ctx ends at the scenario's time limit, and at teardown before the nodes
	// stop. A server that must outlive the nodes runs on T.Context() instead,
	// which ends before T's Cleanup functions run.
	Ctx  context.Context
	Spec Spec
	// L1 is the parent chain with the rollup deployed, nil in a test without one.
	// It closes before T.Context() ends and T's Cleanup functions run.
	L1 *L1Handle
	// L2Info is the scenario's env.L2.Info. A genesis account goes through
	// WithGenesisAccount, because -systest.follower-exec can't see one added here.
	L2Info *arbtest.BlockchainTestInfo
}

// preBuilder is a *PreBuild with its result type erased. One test can hold
// pre-builds of different types.
type preBuilder interface{ run(*PreBuildEnv) any }

func (p *PreBuild[T]) run(s *PreBuildEnv) any { return p.start(s) }

// startPreBuilds runs preBuilds and keeps their results for PreBuild.Get. Call it
// after the rollup deploy and before the first L2 node's config.
func (e *Env) startPreBuilds(ctx context.Context, preBuilds []preBuilder, l2Info *arbtest.BlockchainTestInfo) {
	e.t.Helper()
	if len(preBuilds) == 0 {
		return
	}
	s := PreBuildEnv{T: e.afterNodes, Ctx: ctx, Spec: e.Spec, L1: e.L1, L2Info: l2Info}
	t := s.T
	preBuilt := make(map[any]any, len(preBuilds))
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("pre-build for %q panicked: %v\n%s", s.Spec.Name, r, debug.Stack())
		}
	}()
	for _, p := range preBuilds {
		preBuilt[p] = p.run(&s)
		if s.Ctx.Err() != nil {
			t.Fatalf("systest: pre-build for %q: %v", s.Spec.Name, context.Cause(s.Ctx))
		}
		if t.Failed() {
			t.FailNow()
		}
	}
	e.preBuilt = preBuilt
}

// preBuildT holds the cleanups a run registers before its nodes are up, through
// PreBuildEnv.T or env.Cleanup, for teardown to run after the nodes stop.
type preBuildT struct {
	testing.TB
	name   string
	ctx    context.Context
	cancel context.CancelFunc
	// late is set once teardown stops waiting. A cleanup still running then
	// outlives its test, where a failure would make testing panic.
	late atomic.Bool

	mu       sync.Mutex
	cleanups []func()
	ran      bool
}

func newPreBuildT(t testing.TB, name string) *preBuildT {
	ctx, cancel := context.WithCancel(t.Context())
	return &preBuildT{TB: t, name: name, ctx: ctx, cancel: cancel}
}

func (p *preBuildT) Context() context.Context { return p.ctx }

func (p *preBuildT) pending() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.cleanups) > 0
}

// Cleanup runs fn at once if the cleanups have already run, rather than leak
// what fn releases.
func (p *preBuildT) Cleanup(fn func()) {
	p.mu.Lock()
	if !p.ran {
		p.cleanups = append(p.cleanups, fn)
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	fn()
}

// runCleanups ends Context, as testing does, then runs the cleanups newest
// first. Deferring the rest before each call keeps a Goexit from skipping them.
func (p *preBuildT) runCleanups() {
	p.cancel()
	p.mu.Lock()
	n := len(p.cleanups)
	if n == 0 {
		p.ran = true
		p.mu.Unlock()
		return
	}
	fn := p.cleanups[n-1]
	p.cleanups = p.cleanups[:n-1]
	p.mu.Unlock()
	defer p.runCleanups()
	defer func() {
		r := recover()
		switch {
		case r == nil:
		case p.late.Load():
			log.Printf("systest: %q: build-time cleanup panicked after teardown stopped waiting: %v\n%s", p.name, r, debug.Stack())
		default:
			p.Errorf("build-time cleanup for %q panicked: %v\n%s", p.name, r, debug.Stack())
		}
	}()
	fn()
}
