// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/util/containers"
)

func stubRegistry(t *testing.T, bs ...*builder) {
	t.Helper()
	savedReg, savedNames, savedFrozen := registry.items, registry.names, registry.frozen.Load()
	registry.items = bs
	registry.names = map[string]bool{}
	for _, b := range bs {
		registry.names[b.name] = true
	}
	registry.frozen.Store(false)
	t.Cleanup(func() {
		registry.items, registry.names = savedReg, savedNames
		registry.frozen.Store(savedFrozen)
	})
}

func TestScheduleDoesNotMutateRegistry(t *testing.T) {
	b := newBuilder()
	b.name = "X"
	WithL1()(b)
	stubRegistry(t, b)

	out := schedule(scheduleParams{FollowerExec: "arb-reth"})
	if len(out) != 1 || out[0].Spec.FollowerExec != "arb-reth" || out[0].Spec.Topology != TopologyMultiNode {
		t.Fatalf("scheduled copy not upgraded: %+v", out)
	}
	if b.sequencer.validates || b.followerExec != "" || len(b.checks) != 0 || b.topology() != TopologyL1L2 {
		t.Fatalf("schedule mutated the shared registry builder: %+v", b)
	}
}

func TestScheduleGlobFilter(t *testing.T) {
	eth := newBuilder()
	eth.name = "TransferEth"
	erc := newBuilder()
	erc.name = "TransferErc"
	deploy := newBuilder()
	deploy.name = "Deploy"
	stubRegistry(t, eth, erc, deploy)

	out := schedule(scheduleParams{Tests: map[string]bool{"Transfer*": true, "Deploy": true}})
	if len(out) != 3 {
		t.Fatalf("got %d scheduled tests, want 3 (glob + exact)", len(out))
	}
}

func TestScheduleRejectsDeadPattern(t *testing.T) {
	b := newBuilder()
	b.name = "Keep"
	stubRegistry(t, b)

	defer func() {
		if recover() == nil {
			t.Fatal("want panic for tests pattern matching no registered test")
		}
	}()
	schedule(scheduleParams{Tests: map[string]bool{"Keep": true, "Gone": true}})
}

func TestScheduleRejectsDeadCategory(t *testing.T) {
	b := newBuilder()
	b.name = "Keep"
	stubRegistry(t, b)

	defer func() {
		if recover() == nil {
			t.Fatal("want panic for category with no registered tests")
		}
	}()
	schedule(scheduleParams{Categories: map[string]bool{"ghost": true}})
}

func TestScheduleQuarantine(t *testing.T) {
	cases := []struct {
		name        string
		p           scheduleParams
		wantRun     []string
		wantSkipped []string
	}{
		{"run schedules both", scheduleParams{Quarantine: quarantineRun}, []string{"Stable", "SyncFlaky"}, nil},
		{"skip keeps the quarantined test as a skip", scheduleParams{Quarantine: quarantineSkip}, []string{"Stable"}, []string{"SyncFlaky"}},
		{"only drops the rest", scheduleParams{Quarantine: quarantineOnly}, []string{"SyncFlaky"}, nil},
		{"only with a tests pattern for a stable test", scheduleParams{Quarantine: quarantineOnly, Tests: map[string]bool{"Stable": true}}, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stable := newBuilder()
			stable.name = "Stable"
			flaky := newBuilder()
			flaky.name = "SyncFlaky"
			stubRegistry(t, stable, flaky)

			var run, skipped []string
			for _, it := range schedule(c.p) {
				if it.SkipReason != "" {
					skipped = append(skipped, it.Spec.Name)
				} else {
					run = append(run, it.Spec.Name)
				}
			}
			if !slices.Equal(run, c.wantRun) || !slices.Equal(skipped, c.wantSkipped) {
				t.Fatalf("run %v, skipped %v; want run %v, skipped %v", run, skipped, c.wantRun, c.wantSkipped)
			}
		})
	}
}

func TestScheduleSortsLightestFirst(t *testing.T) {
	light1 := newBuilder()
	light1.name = "Light1"
	heavy := newBuilder()
	heavy.name = "Heavy"
	WithL1()(heavy)
	WithFollower()(heavy)
	light2 := newBuilder()
	light2.name = "Light2"
	stakingValidation := newBuilder()
	stakingValidation.name = "Max"
	WithFollower(Stakes())(stakingValidation)
	stubRegistry(t, light1, heavy, light2, stakingValidation)

	out := schedule(scheduleParams{})
	if len(out) != 4 {
		t.Fatalf("got %d scheduled tests, want 4", len(out))
	}
	for i := 1; i < len(out); i++ {
		if out[i-1].Spec.Weight > out[i].Spec.Weight {
			t.Fatalf("not lightest-first at index %d", i)
		}
	}
	if out[3].Spec.Name != "Max" {
		t.Fatalf("want Max last, got %q", out[3].Spec.Name)
	}
	if out[0].Spec.Name != "Light1" || out[1].Spec.Name != "Light2" {
		t.Fatalf("equal-weight tests not stable: got %q, %q", out[0].Spec.Name, out[1].Spec.Name)
	}
}

func TestScheduleSortsExclusiveLast(t *testing.T) {
	exclusive := newBuilder()
	exclusive.name = "Exclusive"
	WithExclusive()(exclusive)
	stakingValidation := newBuilder()
	stakingValidation.name = "Max"
	WithFollower(Stakes())(stakingValidation)
	light := newBuilder()
	light.name = "Light"
	stubRegistry(t, exclusive, stakingValidation, light)

	out := schedule(scheduleParams{})
	var got []string
	for _, it := range out {
		got = append(got, it.Spec.Name)
	}
	if len(got) != 3 || got[0] != "Light" || got[1] != "Max" || got[2] != "Exclusive" {
		t.Fatalf("got order %v, want [Light Max Exclusive]", got)
	}
}

func TestNamedResolvesBeforeDerivation(t *testing.T) {
	stubRegistry(t)

	closure := func() Scenario { return func(*Env) {} }()
	Test(closure, Named("X"))
	Test(testRunFoo)
	if !registry.names["X"] || !registry.names["Foo"] {
		t.Fatalf("want registrations X and Foo, got %v", registry.names)
	}
}

func TestRegistryFreezePanicsOnLateRegister(t *testing.T) {
	saved := registry.frozen.Load()
	registry.frozen.Store(true)
	t.Cleanup(func() {
		registry.frozen.Store(saved)
	})

	mustPanic(t, "Test called after schedule()", func() {
		Test(testRunFoo, Named("LateRegisteredScenario"))
	})
}

func TestCLIPinsReachScheduledSpec(t *testing.T) {
	b := newBuilder()
	b.name = "Pinned"
	stubRegistry(t, b)

	out := schedule(scheduleParams{ArbOS: containers.Some(params.ArbosVersion_41), StateScheme: containers.Some(StateSchemeHash), DBEngine: containers.Some(DBEnginePebble)})
	if len(out) != 1 {
		t.Fatalf("scheduled %d tests, want 1", len(out))
	}
	if s := out[0].Spec; s.ArbOSVersion.UnwrapOr(0) != params.ArbosVersion_41 || s.StateScheme.UnwrapOr("") != StateSchemeHash || s.DBEngine.UnwrapOr("") != DBEnginePebble {
		t.Fatalf("params pins did not reach Spec: %+v", s)
	}
}

func TestDuplicateRegistrationPanics(t *testing.T) {
	stubRegistry(t)

	Test(testRunFoo, Named("Dup"))
	mustPanic(t, "duplicate", func() {
		Test(testRunFoo, Named("Dup"))
	})
}

func TestCategoryEnabled(t *testing.T) {
	cases := []struct {
		name string
		p    scheduleParams
		cat  string
		want bool
	}{
		{"default cat with empty params", scheduleParams{}, "default", true},
		{"default cat excluded when only challenge listed", scheduleParams{Categories: map[string]bool{"challenge": true}}, "default", false},
		{"challenge enabled when listed", scheduleParams{Categories: map[string]bool{"challenge": true}}, "challenge", true},
		{"no filter runs any category", scheduleParams{}, "challenge", true},
		{"unknown category disabled", scheduleParams{Categories: map[string]bool{"challenge": true}}, "stylus", false},
		{"AllCategories enables any", scheduleParams{AllCategories: true}, "stylus", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.p.categoryEnabled(c.cat)
			if got != c.want {
				t.Errorf("categoryEnabled(%q) = %v, want %v", c.cat, got, c.want)
			}
		})
	}
}

func TestResolvedSchemePrecedence(t *testing.T) {
	p := scheduleParams{StateScheme: containers.Some(StateSchemeHash), DefaultStateScheme: containers.Some(StateSchemePath)}
	if got := p.resolvedScheme(); got.UnwrapOr("") != StateSchemeHash {
		t.Fatalf("resolvedScheme = %q, want explicit pin %q over env default", got.UnwrapOr(""), StateSchemeHash)
	}
	p = scheduleParams{DefaultStateScheme: containers.Some(StateSchemePath)}
	if got := p.resolvedScheme(); got.UnwrapOr("") != StateSchemePath {
		t.Fatalf("resolvedScheme = %q, want env default %q", got.UnwrapOr(""), StateSchemePath)
	}
}

func TestMaxWeight(t *testing.T) {
	cases := []struct {
		name  string
		items []scheduledTest
		want  weight
	}{
		{"empty", nil, 0},
		{"all light", []scheduledTest{{Spec: Spec{Weight: weightLight}}, {Spec: Spec{Weight: weightLight}}}, weightLight},
		{"mixed", []scheduledTest{{Spec: Spec{Weight: weightLight}}, {Spec: Spec{Weight: weightHeavy}}, {Spec: Spec{Weight: weightMedium}}}, weightHeavy},
		{"max present", []scheduledTest{{Spec: Spec{Weight: weightLight}}, {Spec: Spec{Weight: weightMax}}}, weightMax},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := maxWeight(c.items); got != c.want {
				t.Fatalf("maxWeight = %d, want %d", got, c.want)
			}
		})
	}
}

func TestTestRecordsCallerPackage(t *testing.T) {
	stubRegistry(t)

	Test(testRunFoo)
	const want = "github.com/offchainlabs/nitro/system_tests/v2/systest"
	if got := registry.items[0].pkgPath; got != want {
		t.Fatalf("pkgPath = %q, want %q", got, want)
	}
	if got := schedule(scheduleParams{})[0].pkgPath; got != want {
		t.Fatalf("scheduled pkgPath = %q, want %q", got, want)
	}
}

func TestFuncPackage(t *testing.T) {
	for name, want := range map[string]string{
		"github.com/x/pkg.init.0":        "github.com/x/pkg",
		"github.com/x/pkg.fn.func1":      "github.com/x/pkg",
		"github.com/x/pkg.TestCase[...]": "github.com/x/pkg",
		"github.com/x/pkg.(*T).M":        "github.com/x/pkg",
		"main.main":                      "main",
		"gopkg.in/yaml%2ev3.Marshal":     "gopkg.in/yaml%2ev3",
	} {
		if got := funcPackage(name); got != want {
			t.Errorf("funcPackage(%q) = %q, want %q", name, got, want)
		}
	}
}

func testRunWithTips(tips []uint64) Scenario { return func(*Env) {} }

func TestTestCaseNamesAfterFactory(t *testing.T) {
	stubRegistry(t)

	TestCase(testRunWithTips, "Ascending", []uint64{1, 2})
	TestCase(testRunWithTips, "Descending", []uint64{2, 1})
	if !registry.names["WithTipsAscending"] || !registry.names["WithTipsDescending"] {
		t.Fatalf("want WithTipsAscending and WithTipsDescending, got %v", registry.names)
	}
	mustPanic(t, "duplicate", func() {
		TestCase(testRunWithTips, "Ascending", []uint64{3})
	})
}

func TestTestCaseRejectsNamedAndSlash(t *testing.T) {
	stubRegistry(t)

	mustPanic(t, "Named applied twice", func() {
		TestCase(testRunWithTips, "X", nil, Named("Other"))
	})
	mustPanic(t, "must not contain '/'", func() {
		TestCase(testRunWithTips, "a/b", nil)
	})
}
