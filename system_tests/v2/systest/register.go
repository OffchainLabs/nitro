// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"fmt"
	"maps"
	"path"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/testhelpers/env"
)

// defaultCategory is the implicit category of tests without WithCategory.
const defaultCategory = "default"

// quarantineMode selects how schedule treats a quarantined test, one whose
// name contains "Flaky" as in v1.
type quarantineMode int

const (
	quarantineRun quarantineMode = iota
	quarantineSkip
	quarantineOnly
)

func isQuarantined(name string) bool { return strings.Contains(name, "Flaky") }

// scheduleParams is schedule's input: filters, axis pins, matrix axes, and
// feature toggles. The zero value schedules everything with test defaults.
type scheduleParams struct {
	Tests            map[string]bool
	Categories       map[string]bool
	ArbOS            containers.Option[uint64]
	StateScheme      containers.Option[StateScheme]
	DBEngine         containers.Option[DBEngine]
	MatrixArbOS      []uint64
	MatrixStates     []StateScheme
	MatrixDBs        []DBEngine
	MatrixValidators []ValidatorKind

	AllCategories bool
	// DefaultStateScheme is the ambient scheme used
	// when neither the test nor StateScheme pins one; resolved by the params producer.
	DefaultStateScheme containers.Option[StateScheme]
	// FollowerExec is the external exec client binary eligible tests run their
	// follower on. Empty = in-process geth followers only.
	FollowerExec string
	Quarantine   quarantineMode
}

// resolvedScheme returns the explicit StateScheme pin, else the ambient default.
func (p scheduleParams) resolvedScheme() containers.Option[StateScheme] {
	if p.StateScheme.IsSome() {
		return p.StateScheme
	}
	return p.DefaultStateScheme
}

// categoryEnabled reports whether a test's category should run: only listed
// categories run; an empty list means no filter, like the Tests filter.
func (p scheduleParams) categoryEnabled(cat string) bool {
	if p.AllCategories || len(p.Categories) == 0 {
		return true
	}
	return p.Categories[cat]
}

// envDefaultScheme is the ambient state scheme when params pin none.
func envDefaultScheme() containers.Option[StateScheme] {
	if s := env.GetTestStateScheme(); s != "" {
		return containers.Some(StateScheme(s))
	}
	return containers.None[StateScheme]()
}

// Test registers a test scenario. Collect into a package-level slice:
//
//	var transferTests = []systest.Scenario{systest.Test(testRunTransfer)}
//
// Naming convention: name the scenario func "testRunX"; the framework strips
// the prefix to produce the test name ("Transfer"). Override with Named("X")
// when the same scenario is registered under multiple configs or when the
// func name doesn't follow the convention. A name containing "Flaky"
// quarantines the test: TestRunner skips it by default, and runs only
// quarantined tests when -systest.flaky is set.
//
// Panics on duplicate names or on registration after schedule() — i.e.
// after the TestRunner has started.
func Test(scenario Scenario, opts ...TestOption) Scenario {
	register(callerPackage(), scenario, opts)
	return scenario
}

// TestCase registers newScenario(params) as one test, named as Test would name newScenario with
// caseName appended, so TestCase(testRunTipOrder, "Ascending", tips) registers TipOrderAscending.
// No "/" joins the two, because -systest.tests globs can't match across one. Passing Named panics.
func TestCase[P any](newScenario func(P) Scenario, caseName string, params P, opts ...TestOption) {
	register(callerPackage(), newScenario(params), append([]TestOption{Named(derivedName(newScenario) + caseName)}, opts...))
}

func register(pkgPath string, scenario Scenario, opts []TestOption) {
	b := newBuilder()
	b.scenario = scenario
	b.pkgPath = pkgPath
	for _, o := range opts {
		o(b)
	}
	if b.name == "" {
		b.name = derivedName(scenario)
	}
	b.validate()

	registry.mu.Lock()
	defer registry.mu.Unlock()

	if registry.frozen.Load() {
		panic("systest: Test called after schedule() — registration must complete during package init")
	}
	name := b.name
	if registry.names[name] {
		panic(fmt.Sprintf("systest: duplicate test registration %q (use systest.Named to disambiguate)", name))
	}
	registry.names[name] = true
	registry.items = append(registry.items, b)
}

// testRegistry is the process-wide set of registered tests.
type testRegistry struct {
	mu     sync.Mutex
	items  []*builder
	names  map[string]bool
	frozen atomic.Bool
}

var registry = testRegistry{names: map[string]bool{}}

// registrySnapshot returns the registry as it stood at call time. Internal;
// callers don't mutate the shared builders — schedule clones before mutating.
func registrySnapshot() []*builder {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	out := make([]*builder, len(registry.items))
	copy(out, registry.items)
	return out
}

// schedule applies params filters and matrix expansion. Freezes the registry —
// subsequent Test calls panic.
func schedule(sp scheduleParams) []scheduledTest {
	registry.frozen.Store(true)
	unmatchedTests := maps.Clone(sp.Tests)
	unmatchedCategories := maps.Clone(sp.Categories)
	delete(unmatchedCategories, defaultCategory)
	var out []scheduledTest
	for _, orig := range registrySnapshot() {
		delete(unmatchedCategories, orig.category)
		match := len(sp.Tests) == 0
		for p := range sp.Tests {
			if ok, _ := path.Match(p, orig.name); ok {
				delete(unmatchedTests, p)
				match = true
			}
		}
		if !match {
			continue
		}
		if sp.Quarantine == quarantineOnly && !isQuarantined(orig.name) {
			continue
		}
		// Mutate a copy, not the shared registry builder; clone() drops dims, restore for expansion.
		b := orig.clone()
		b.dims = orig.dims
		applyFollowerExec(b, sp)
		out = append(out, expandMatrix(b, sp)...)
	}
	for p := range unmatchedTests {
		panic(fmt.Sprintf("systest: tests pattern %q matched no registered test", p))
	}
	for c := range unmatchedCategories {
		panic(fmt.Sprintf("systest: category %q has no registered tests", c))
	}
	// Lightest-first: heaviest-first measured slower than unweighted on today's
	// wait-dominated scenarios. Revisit if CPU-bound ones land.
	// Exclusive tests go last. The pool then drains once rather than before each one.
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].Spec, out[j].Spec
		if a.Exclusive != b.Exclusive {
			return b.Exclusive
		}
		return a.Weight < b.Weight
	})
	return out
}

// callerPackage returns the import path of the package that called its
// caller, such as the suite package whose init calls Test.
func callerPackage() string {
	pc, _, _, ok := runtime.Caller(2)
	if !ok {
		panic("systest: no caller to take a package from")
	}
	return funcPackage(runtime.FuncForPC(pc).Name())
}

// funcPackage returns the import path in a runtime function name such as
// "github.com/x/pkg.init.0". The runtime writes a dot in the path's last
// element as %2e, so the first dot after the last slash ends the path.
func funcPackage(name string) string {
	slash := strings.LastIndex(name, "/")
	if dot := strings.Index(name[slash+1:], "."); dot >= 0 {
		return name[:slash+1+dot]
	}
	return name
}

// scheduledTest is one resolved run produced by schedule. The runner iterates
// over a slice of these and dispatches each to a worker.
type scheduledTest struct {
	Spec       Spec
	Scenario   Scenario
	Setups     []func(*Env)
	Checks     []Hook
	SkipReason string
	// OptedOut means the test's own SkipOnRace, SkipOnStateSchemes, or Flaky name skips this run,
	// even when SkipReason names a conflict.
	OptedOut  bool
	pkgPath   string
	overrides overrides
}

// maxWeight returns the heaviest weight among runnable scheduled tests, or 0
// for empty input. Skipped items never acquire, so they don't size the pool.
func maxWeight(items []scheduledTest) weight {
	var m weight
	for _, it := range items {
		if it.SkipReason == "" && it.Spec.Weight > m {
			m = it.Spec.Weight
		}
	}
	return m
}
