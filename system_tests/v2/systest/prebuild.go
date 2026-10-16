// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"runtime/debug"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
)

// PreBuild is a resource a test starts before its nodes build, such as a server
// whose address goes into node config. Register it with WithPreBuild.
type PreBuild[T any] struct {
	start func(*PreBuildEnv) T
}

// NewPreBuild returns a PreBuild whose start runs once per run, concurrently
// across matrix cells. start must not share mutable state between calls.
// Panics if start is nil.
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

// PreBuildEnv is what a PreBuild's start gets. No node exists yet.
type PreBuildEnv struct {
	// T fails the run. Its Cleanup functions run after the nodes stop, and a
	// panic in one ends the test binary.
	T testing.TB
	// Ctx ends at the scenario's time limit, and at teardown before the nodes
	// stop. A server that must outlive the nodes runs on T.Context() instead.
	Ctx  context.Context
	Spec Spec
	ov   *overrides
}

// NodeConfig mutates the consensus config of every L2 node in this run, after
// the WithNodeConfig hooks. Unlike those, f may close over what start created.
func (s *PreBuildEnv) NodeConfig(f func(*arbnode.Config)) {
	s.ov.NodeConfig = append(s.ov.NodeConfig, func(c *NodeConfig, _ *Env) { f(c.Node) })
}

// ExecConfig mutates the execution config. Same contract as NodeConfig.
func (s *PreBuildEnv) ExecConfig(f func(*gethexec.Config)) {
	s.ov.NodeConfig = append(s.ov.NodeConfig, func(c *NodeConfig, _ *Env) { f(c.Exec) })
}

// StackConfig mutates the geth stack config. Same contract as NodeConfig.
func (s *PreBuildEnv) StackConfig(f func(*node.Config)) {
	s.ov.NodeConfig = append(s.ov.NodeConfig, func(c *NodeConfig, _ *Env) { f(c.Stack) })
}

// preBuilder is a *PreBuild with its result type erased. One test can hold
// pre-builds of different types.
type preBuilder interface{ run(*PreBuildEnv) any }

func (p *PreBuild[T]) run(s *PreBuildEnv) any { return p.start(s) }

// runPreBuilds starts ov's pre-builds and returns ov with their results and
// config mutators. Clipping keeps the appends off the cell's shared backing arrays.
func runPreBuilds(t testing.TB, ctx context.Context, spec Spec, ov overrides) overrides {
	t.Helper()
	if len(ov.preBuilds) == 0 {
		return ov
	}
	ov.NodeConfig = slices.Clip(ov.NodeConfig)
	ov.preBuilt = make(map[any]any, len(ov.preBuilds))
	s := &PreBuildEnv{T: t, Ctx: ctx, Spec: spec, ov: &ov}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("pre-build for %q panicked: %v\n%s", spec.Name, r, debug.Stack())
		}
	}()
	for _, p := range ov.preBuilds {
		ov.preBuilt[p] = p.run(s)
		if ctx.Err() != nil {
			t.Fatalf("systest: pre-build for %q: %v", spec.Name, context.Cause(ctx))
		}
		if t.Failed() {
			t.FailNow()
		}
	}
	return ov
}
