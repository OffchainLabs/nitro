// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/offchainlabs/nitro/execution/gethexec"
)

// stubBuild records the build and hands the run's pre-build results to the
// Env, as the real builders do.
func stubBuild(t testing.TB, order *[]string, got *overrides) buildFunc {
	return func(ctx context.Context, _ Spec, ov overrides) (*Env, func()) {
		*order = append(*order, "build")
		*got = ov
		return &Env{t: t, Ctx: ctx, preBuilt: ov.preBuilt}, func() { *order = append(*order, "nodes") }
	}
}

func preBuildItem(scenario Scenario, opts ...TestOption) scheduledTest {
	b := newBuilder()
	b.name = "X"
	b.scenario = scenario
	for _, o := range opts {
		o(b)
	}
	b.timeout = time.Minute
	return expandMatrix(b, scheduleParams{})[0]
}

func TestPreBuildRunsBeforeBuildAndReachesScenario(t *testing.T) {
	rt := &recordingT{}
	var order []string
	var got overrides
	url := NewPreBuild(func(s *PreBuildEnv) string {
		order = append(order, "start")
		s.ExecConfig(func(c *gethexec.Config) { c.TransactionFiltering.FilteringReportRPCClient.URL = "per-run" })
		return "per-run"
	})
	static := WithExecConfigOverride(func(c *gethexec.Config) { c.TransactionFiltering.FilteringReportRPCClient.URL = "static" })
	item := preBuildItem(func(e *Env) { order = append(order, "scenario "+url.Get(e)) }, static, WithPreBuild(url))

	runOneWith(rt, item, stubBuild(rt, &order, &got))

	want := []string{"start", "build", "scenario per-run", "nodes"}
	if !slices.Equal(order, want) {
		t.Errorf("order %v, want %v", order, want)
	}
	var cfg gethexec.Config
	for _, f := range got.NodeConfig {
		f(&NodeConfig{Exec: &cfg}, nil)
	}
	if cfg.TransactionFiltering.FilteringReportRPCClient.URL != "per-run" {
		t.Errorf("pre-build mutator must run after the static override, got %q", cfg.TransactionFiltering.FilteringReportRPCClient.URL)
	}
	if rt.errCount() != 0 {
		t.Errorf("unexpected errors: %v", rt.errors)
	}
}

func TestPreBuildMutatorsStayPerRun(t *testing.T) {
	p := NewPreBuild(func(s *PreBuildEnv) int {
		s.ExecConfig(func(c *gethexec.Config) { c.TransactionFiltering.FilteringReportRPCClient.URL = s.Spec.Name })
		return 0
	})
	base := preBuildItem(func(*Env) {}, WithExecConfigOverride(func(*gethexec.Config) {}), WithPreBuild(p)).overrides
	// Spare capacity is what an unclipped append would write into.
	base.NodeConfig = append(make([]func(*NodeConfig, *Env), 0, 4), base.NodeConfig...)
	for _, name := range []string{"a", "b"} {
		ov := runPreBuilds(&recordingT{}, context.Background(), Spec{Name: name}, base)
		var cfg gethexec.Config
		ov.NodeConfig[1](&NodeConfig{Exec: &cfg}, nil)
		if got := cfg.TransactionFiltering.FilteringReportRPCClient.URL; got != name {
			t.Errorf("run %q applied %q", name, got)
		}
	}
	if base.NodeConfig[:2][1] != nil {
		t.Error("a run's mutator was written into the cell's shared backing array")
	}
}

func TestPreBuildCleanupRunsAfterNodesStop(t *testing.T) {
	var order []string
	var got overrides
	server := NewPreBuild(func(s *PreBuildEnv) int {
		s.T.Cleanup(func() { order = append(order, "server") })
		return 0
	})
	item := preBuildItem(func(*Env) {}, WithPreBuild(server))
	t.Run("run", func(t *testing.T) { runOneWith(t, item, stubBuild(t, &order, &got)) })

	want := []string{"build", "nodes", "server"}
	if !slices.Equal(order, want) {
		t.Errorf("order %v, want %v", order, want)
	}
}

func TestPreBuildFailureSkipsBuildAndCleansUp(t *testing.T) {
	cases := []struct {
		name    string
		start   func(*PreBuildEnv)
		wantErr string
	}{
		{"fatal", func(s *PreBuildEnv) { s.T.Fatalf("server failed to start") }, "server failed to start"},
		{"errorf", func(s *PreBuildEnv) { s.T.Errorf("server failed to start") }, "server failed to start"},
		{"panic", func(*PreBuildEnv) { panic("server boom") }, `pre-build for "X" panicked: server boom`},
		{"deadline", func(s *PreBuildEnv) { <-s.Ctx.Done() }, `pre-build for "X"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rt := &recordingT{}
			var order []string
			var got overrides
			first := NewPreBuild(func(s *PreBuildEnv) int {
				s.T.Cleanup(func() { order = append(order, "first stopped") })
				return 0
			})
			failing := NewPreBuild(func(s *PreBuildEnv) int { c.start(s); return 0 })
			item := preBuildItem(func(*Env) { order = append(order, "scenario") }, WithPreBuild(first), WithPreBuild(failing))
			item.Spec.Timeout = 50 * time.Millisecond

			done := make(chan struct{})
			go func() {
				defer close(done)
				runOneWith(rt, item, stubBuild(rt, &order, &got))
			}()
			<-done
			rt.runCleanups()

			if want := []string{"first stopped"}; !slices.Equal(order, want) {
				t.Errorf("order %v, want %v", order, want)
			}
			if rt.errCount() != 1 || !strings.Contains(rt.errors[0], c.wantErr) {
				t.Errorf("want one error containing %q, got %v", c.wantErr, rt.errors)
			}
		})
	}
}

func TestPreBuildGetWithoutRegistrationFails(t *testing.T) {
	rt := &recordingT{}
	p := NewPreBuild(func(*PreBuildEnv) int { return 1 })
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Get(&Env{t: rt})
	}()
	<-done
	if rt.errCount() != 1 {
		t.Errorf("want one error, got %d: %v", rt.errCount(), rt.errors)
	}
}

func TestPreBuildRegistrationPanics(t *testing.T) {
	p := NewPreBuild(func(*PreBuildEnv) int { return 0 })
	mustPanic(t, "start must be non-nil", func() { NewPreBuild[int](nil) })
	mustPanic(t, "non-nil PreBuild", func() { WithPreBuild[int](nil) })
	mustPanic(t, "applied twice", func() { preBuildItem(func(*Env) {}, WithPreBuild(p), WithPreBuild(p)) })
}

func TestPreBuildGetReturnsNilInterface(t *testing.T) {
	rt := &recordingT{}
	p := NewPreBuild(func(*PreBuildEnv) error { return nil })
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := p.Get(&Env{t: rt, preBuilt: map[any]any{p: error(nil)}}); err != nil {
			t.Errorf("Get returned %v, want nil", err)
		}
	}()
	<-done
	if rt.errCount() != 0 {
		t.Errorf("a registered nil result must not fail the scenario: %v", rt.errors)
	}
}
