// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbos"
	"github.com/offchainlabs/nitro/execution/gethexec"
)

func stubBuild(order *[]string, got *overrides) buildFunc {
	return func(ctx context.Context, env *Env, ov overrides) func() {
		ov = env.startPreBuilds(ctx, ov, nil)
		*order = append(*order, "build")
		*got = ov
		return func() { *order = append(*order, "nodes") }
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

	runOneWith(rt, item, stubBuild(&order, &got))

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
		ov := runPreBuilds(PreBuildEnv{T: &recordingT{}, Ctx: context.Background(), Spec: Spec{Name: name}}, base)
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
	t.Run("run", func(t *testing.T) { runOneWith(t, item, stubBuild(&order, &got)) })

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
				runOneWith(rt, item, stubBuild(&order, &got))
			}()
			<-done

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

// runHungEnvCleanup runs server under a scenario whose env.Cleanup blocks until
// release closes.
func runHungEnvCleanup(server *PreBuild[int], release <-chan struct{}) *recordingT {
	rt := &recordingT{}
	item := preBuildItem(func(e *Env) { e.Cleanup(func() { hangInStop(release) }) }, WithPreBuild(server))
	item.Spec.Timeout = 20 * teardownTimeout
	runOneWith(rt, item, nodesBuild(func() {}))
	return rt
}

func TestPreBuildHungStopFailsOnlyThatScenario(t *testing.T) {
	shortTeardownTimeout(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	hung := NewPreBuild(func(s *PreBuildEnv) int {
		s.T.Cleanup(func() { hangInStop(release) })
		return 0
	})
	rt := &recordingT{}
	item := preBuildItem(func(*Env) {}, WithPreBuild(hung))
	item.Spec.FollowerExec = "arb-reth"
	start := time.Now()
	runOneWith(rt, item, nodesBuild(func() {}))
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("runOneWith took %v with a hung pre-build stop", elapsed)
	}
	if rt.errCount() != 1 {
		t.Fatalf("want 1 error from the hung stop, got %d: %v", rt.errCount(), rt.errors)
	}
	if msg := rt.errors[0]; !strings.Contains(msg, `"X"`) || !strings.Contains(msg, "hangInStop") || !strings.Contains(msg, "build-time servers are leaked") {
		t.Errorf("error must name the scenario, the leaked servers, and the stuck stack, got %q", msg)
	}
	if teardownAbandoned.Load() {
		t.Error("a hung pre-build stop must leave the shared validation nodes to RunTestMain")
	}

	next := &recordingT{}
	ran := false
	nextItem := preBuildItem(func(*Env) { ran = true })
	nextItem.Spec.FollowerExec = "arb-reth"
	runOneWith(next, nextItem, nodesBuild(func() {}))
	if !ran || next.errCount() != 0 {
		t.Errorf("next follower-exec scenario: ran=%v errors=%v", ran, next.errors)
	}
}

func TestPreBuildStopsRunAfterAbandonedEnvCleanup(t *testing.T) {
	shortTeardownTimeout(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stopped := make(chan struct{})
	server := NewPreBuild(func(s *PreBuildEnv) int {
		s.T.Cleanup(func() { close(stopped) })
		return 0
	})
	runHungEnvCleanup(server, release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second): //nolint:forbidigo // bounds a wait for a stop that may never run
		t.Fatal("pre-build stop never ran after env.Cleanup was abandoned")
	}
}

func TestPreBuildLatePanicSkipsFinishedTest(t *testing.T) {
	shortTeardownTimeout(t)
	release := make(chan struct{})
	done := make(chan struct{})
	server := NewPreBuild(func(s *PreBuildEnv) int {
		s.T.Cleanup(func() { close(done) })
		s.T.Cleanup(func() { <-release; panic("boom") })
		return 0
	})
	rt := runHungEnvCleanup(server, release)
	close(release)
	<-done
	if rt.errCount() != 1 || !strings.Contains(rt.errors[0], "hangInStop") {
		t.Errorf("want only the hang's error, got %v", rt.errors)
	}
}

func TestPreBuildContextEndsBeforeItsStops(t *testing.T) {
	shortTeardownTimeout(t)
	// A loaded -race runner can take over 50ms to run the stop the cancel frees.
	teardownTimeout = 250 * time.Millisecond
	server := NewPreBuild(func(s *PreBuildEnv) int {
		exited := make(chan struct{})
		go func() {
			<-s.T.Context().Done()
			close(exited)
		}()
		s.T.Cleanup(func() { <-exited })
		return 0
	})
	rt := &recordingT{}
	runOneWith(rt, preBuildItem(func(*Env) {}, WithPreBuild(server)), nodesBuild(func() {}))
	if rt.errCount() != 0 {
		t.Errorf("a stop waiting on T.Context() must not hang: %v", rt.errors)
	}
}

func TestPreBuildFailedStopStillRunsOlderStops(t *testing.T) {
	cases := []struct {
		name    string
		stop    func(*PreBuildEnv)
		wantErr string
	}{
		{"panic", func(*PreBuildEnv) { panic("stop boom") }, "stop boom"},
		{"fatal", func(s *PreBuildEnv) { s.T.Fatalf("stop failed") }, "stop failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stopped := false
			server := NewPreBuild(func(s *PreBuildEnv) int {
				s.T.Cleanup(func() { stopped = true })
				s.T.Cleanup(func() { c.stop(s) })
				return 0
			})
			rt := &recordingT{}
			runOneWith(rt, preBuildItem(func(*Env) {}, WithPreBuild(server)), nodesBuild(func() {}))
			if !stopped {
				t.Error("the older stop did not run")
			}
			if rt.errCount() != 1 || !strings.Contains(rt.errors[0], c.wantErr) {
				t.Errorf("want one error containing %q, got %v", c.wantErr, rt.errors)
			}
		})
	}
}

func TestPreBuildStopsRunAfterUnboundedNodeCleanupPanics(t *testing.T) {
	saved := *cli.testTimeout
	t.Cleanup(func() { *cli.testTimeout = saved })
	*cli.testTimeout = 0
	stopped := false
	server := NewPreBuild(func(s *PreBuildEnv) int {
		s.T.Cleanup(func() { stopped = true })
		return 0
	})
	rt := &recordingT{}
	item := preBuildItem(func(*Env) {}, WithPreBuild(server))
	item.Spec.Timeout = 0
	runOneWith(rt, item, nodesBuild(func() { panic("node cleanup") }))
	if !stopped {
		t.Error("a panicking node cleanup must not skip the pre-build stops")
	}
	if rt.errCount() != 1 || !strings.Contains(rt.errors[0], "node cleanup") {
		t.Errorf("want only the panic's error, got %v", rt.errors)
	}
}

func TestPreBuildContextEndsWithoutAnyCleanup(t *testing.T) {
	var ctx context.Context
	server := NewPreBuild(func(s *PreBuildEnv) int {
		ctx = s.T.Context()
		return 0
	})
	rt := &recordingT{}
	runOneWith(rt, preBuildItem(func(*Env) {}, WithPreBuild(server)), nodesBuild(func() {}))
	if ctx.Err() == nil {
		t.Fatal("a pre-build that registered no cleanup kept a live T.Context() after teardown")
	}
}

func TestPreBuildSendsOnTheDeployedParentChain(t *testing.T) {
	amount := big.NewInt(1e12)
	posted := NewPreBuild(func(s *PreBuildEnv) *types.Transaction {
		s.L2Info.GenerateAccount("Receiver")
		tx := s.L2Info.PrepareTx("Faucet", "Receiver", s.L2Info.TransferGas, amount, nil)
		data, err := tx.MarshalBinary()
		if err != nil {
			s.T.Fatal(err)
		}
		opts := s.L1.Info.GetDefaultTransactOpts("User", s.Ctx)
		s.L1.Succeeds(s.L1.DelayedInbox().SendL2Message(&opts, append([]byte{arbos.L2MessageKind_SignedTx}, data...)))
		return tx
	})
	runOne(t, preBuildItem(func(env *Env) {
		env.L1.WaitForDelayBlocks()
		env.L2.Succeeds(posted.Get(env), nil)
		env.EqualBig(amount, env.L2.BalanceAt(env.L2.Info.GetAddress("Receiver")), "Receiver balance")
	}, WithL1(), WithPreBuild(posted)))
}
