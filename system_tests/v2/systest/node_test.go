// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"reflect"
	"strings"
	"testing"
)

func TestNodeOptionPanics(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want string
	}{
		{"role twice on one node", []TestOption{WithL1(), WithFollower(Sequences(), Sequences())}, "Sequences given twice to one node"},
		{"role twice across WithSequencer calls", []TestOption{WithSequencer(Validates()), WithSequencer(Validates())}, "Validates given twice to one node"},
		{"AddressFilter twice", []TestOption{WithSequencer(AddressFilter()), WithSequencer(AddressFilter())}, "AddressFilter given twice to one node"},
		{"AddressFilter on an L3 follower", []TestOption{WithL1(), WithL3(), WithL3Follower(AddressFilter())}, "WithL3Follower takes only Config hooks"},
		{"Sequences on the sequencer", []TestOption{WithSequencer(Sequences())}, "Sequences is for followers"},
		{"ExecutionClientOnly on the sequencer", []TestOption{WithSequencer(ExecutionClientOnly())}, "ExecutionClientOnly is for followers"},
		{"ExecutionClientOnly with Validates", []TestOption{WithFollower(Validates(), ExecutionClientOnly())}, "Validates conflicts with ExecutionClientOnly"},
		{"ExecutionClientOnly with Sequences", []TestOption{WithL1(), WithFollower(Sequences(), ExecutionClientOnly())}, "Sequences conflicts with ExecutionClientOnly"},
		{"ValidatesOnRequest with Validates", []TestOption{WithSequencer(Validates(), ValidatesOnRequest())}, "Validates conflicts with ValidatesOnRequest"},
		{"ValidatesOnRequest with ExecutionClientOnly", []TestOption{WithFollower(ValidatesOnRequest(), ExecutionClientOnly())}, "ValidatesOnRequest conflicts with ExecutionClientOnly"},
		{"StartsLater on the sequencer", []TestOption{WithSequencer(StartsLater())}, "StartsLater is for followers"},
		{"ExpectsFatal on the sequencer", []TestOption{WithSequencer(ExpectsFatal())}, "ExpectsFatal is for followers"},
		{"ExpectsFatal with Validates", []TestOption{WithFollower(ExpectsFatal(), Validates())}, "ExpectsFatal conflicts with Validates and Stakes"},
		{"ExpectsFatal with a validating sequencer", []TestOption{WithSequencer(Validates()), WithFollower(ExpectsFatal())}, "ExpectsFatal conflicts with Validates and Stakes"},
		{"ExpectsFatal with a staking follower", []TestOption{WithFollower(ExpectsFatal()), WithFollower(Stakes())}, "ExpectsFatal conflicts with Validates and Stakes"},
		{"ExpectsFatal on an L3 follower", []TestOption{WithL1(), WithL3(), WithL3Follower(ExpectsFatal())}, "WithL3Follower takes only Config hooks"},
		{"StartsLater on an L3 follower", []TestOption{WithL1(), WithL3(), WithL3Follower(StartsLater())}, "WithL3Follower takes only Config hooks"},
		{"ParentChainOnly on the sequencer", []TestOption{WithSequencer(ParentChainOnly())}, "ParentChainOnly is for followers"},
		{"ParentChainOnly with Sequences", []TestOption{WithL1(), WithFollower(Sequences(), ParentChainOnly())}, "Sequences conflicts with ParentChainOnly"},
		{"ParentChainOnly on an L3 follower", []TestOption{WithL1(), WithL3(), WithL3Follower(ParentChainOnly())}, "WithL3Follower takes only Config hooks"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mustPanic(t, c.want, func() {
				b := newBuilder()
				for _, o := range c.opts {
					o(b)
				}
				b.validate()
			})
		})
	}
}

func TestWithSequencerAccumulates(t *testing.T) {
	b := newBuilder()
	WithSequencer()(b)
	WithSequencer(Validates())(b)
	b.validate()
	if !b.sequencer.validates {
		t.Fatal("a later WithSequencer call dropped Validates")
	}
	if got := b.topology(); got != TopologyL1L2 {
		t.Fatalf("topology = %v, want TopologyL1L2, because Validates adds the parent chain", got)
	}
}

func TestValidatingFollowerAddsTheParentChain(t *testing.T) {
	b := newBuilder()
	WithFollower(Validates())(b)
	b.validate()
	if got := b.topology(); got != TopologyMultiNode {
		t.Fatalf("topology = %v, want TopologyMultiNode", got)
	}
}

func TestValidatesOnRequestRunsNoBlockValidatorAndNoCheck(t *testing.T) {
	b := newBuilder()
	b.name = "X"
	WithSequencer(ValidatesOnRequest())(b)
	b.validate()
	if got := b.topology(); got != TopologyL1L2 {
		t.Fatalf("topology = %v, want TopologyL1L2, because ValidatesOnRequest adds the parent chain", got)
	}
	if w := b.weight(); w != 2 {
		t.Fatalf("weight = %d, want 2, because no block validator runs", w)
	}
	cell := expandMatrix(b, scheduleParams{})[0]
	if len(cell.Checks) != 0 {
		t.Fatalf("checks = %d, want none", len(cell.Checks))
	}
	if cell.Spec.validator.IsNone() {
		t.Fatal("no validator kind for the node's valnode")
	}
}

func TestAnUnstartedFollowerFailsTheChecksAndRestart(t *testing.T) {
	unstarted := &L2Handle{ChainHandle: ChainHandle{name: "follower"}, unstarted: true}
	e := &Env{L2: &L2Handle{stop: func() {}}, L2Followers: []*L2Handle{unstarted}}
	if err := e.requireRunning(); err == nil || !strings.Contains(err.Error(), "never started follower; call Start") {
		t.Errorf("requireRunning = %v, want the never-started error", err)
	}
	if err := unstarted.restartable(); err == nil || !strings.Contains(err.Error(), "call Start") {
		t.Errorf("restartable = %v, want the call-Start error", err)
	}
}

func TestAStoppedL3NodeFailsTheChecks(t *testing.T) {
	running := &L2Handle{stop: func() {}}
	stopped := func(name string) *L2Handle { return &L2Handle{ChainHandle: ChainHandle{name: name}} }
	cases := []struct {
		env  *Env
		want string
	}{
		{&Env{L2: running, L3: stopped("l3")}, "the scenario left l3 stopped"},
		{&Env{L2: running, L3: running, L3Followers: []*L2Handle{stopped("l3-follower")}}, "the scenario left l3-follower stopped"},
	}
	for _, c := range cases {
		if err := c.env.requireRunning(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("requireRunning = %v, want an error containing %q", err, c.want)
		}
	}
}

func TestWaitForFollowersSyncAcceptsOnlyL3Followers(t *testing.T) {
	failures := recordFailures(func(e *Env) {
		e.L2 = &L2Handle{stop: func() {}}
		e.L3 = &L2Handle{stop: func() {}}
		e.L3Followers = []*L2Handle{{ChainHandle: ChainHandle{name: "l3-follower"}}}
		e.WaitForFollowersSync()
	})
	if len(failures) != 1 || !strings.Contains(failures[0], "the scenario left l3-follower stopped") {
		t.Fatalf("failures = %q, want one saying the scenario left l3-follower stopped", failures)
	}
}

func TestStartRejectsAFollowerNotWaitingToStart(t *testing.T) {
	failures := recordFailures(func(e *Env) {
		(&L2Handle{ChainHandle: ChainHandle{e: e, name: "follower"}}).Start()
	})
	if len(failures) != 1 || !strings.Contains(failures[0], "follower isn't waiting to start") {
		t.Fatalf("failures = %q, want one saying the follower isn't waiting to start", failures)
	}
}

func TestAStartsLaterFollowerGetsTheStartedCheck(t *testing.T) {
	b := newBuilder()
	b.name = "X"
	WithL1()(b)
	WithFollower(StartsLater())(b)
	checks := expandMatrix(b, scheduleParams{})[0].Checks
	if len(checks) != 1 || reflect.ValueOf(checks[0]).Pointer() != reflect.ValueOf(requireStarted).Pointer() {
		t.Fatalf("checks = %d, want only requireStarted", len(checks))
	}
}

func TestWithAddressFilterMayRepeat(t *testing.T) {
	b := newBuilder()
	WithAddressFilter()(b)
	WithAddressFilter()(b)
	if !b.sequencer.addressFilter {
		t.Fatal("WithAddressFilter left the sequencer without a filter")
	}
}

func TestFollowerWithoutAParentChain(t *testing.T) {
	b := newBuilder()
	WithFollower()(b)
	b.validate()
	if got := b.topology(); got != TopologyMultiNode {
		t.Fatalf("topology = %v, want TopologyMultiNode", got)
	}
	if b.freeze("").parentChain {
		t.Fatal("a follower added a parent chain")
	}
}

func TestParentChainRolesAddTheParentChain(t *testing.T) {
	cases := []struct {
		opt  TestOption
		want Topology
	}{
		{WithSequencer(ParentChainFaults()), TopologyL1L2},
		{WithFollower(ParentChainFaults()), TopologyMultiNode},
		{WithFollower(ParentChainOnly()), TopologyMultiNode},
	}
	for _, c := range cases {
		b := newBuilder()
		c.opt(b)
		b.validate()
		if got := b.topology(); got != c.want {
			t.Fatalf("topology = %v, want %v", got, c.want)
		}
	}
}
