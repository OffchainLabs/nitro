// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"flag"
	"fmt"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/offchainlabs/nitro/util/containers"
)

var (
	flagTests       = flag.String("systest.tests", "", "comma-separated glob patterns matched against test names such as Transfer, not subtest paths (default: all). A pattern that matches no test panics")
	flagCategories  = flag.String("systest.categories", defaultCategory, "comma-separated categories to run. Tests without WithCategory are in the \"default\" category. Naming a category that has no tests panics")
	flagMaxWeight   = flag.Int("systest.max-weight", 0, "maximum total weight of the tests running at once (0 = GOMAXPROCS). A test weighs 1 to 4 depending on its topology. The limit rises if the heaviest scheduled test would not fit")
	flagArbOS       = flag.Uint64("systest.arbos", 0, "ArbOS version for every test (0 = each test's default). Skips tests that declare a different version with WithArbOS or whose MinArbOS or MaxArbOS excludes this one")
	flagStateScheme = flag.String("systest.state-scheme", "", "state scheme for every test, hash or path (default: the --test_state_scheme value, else hash). Skips tests that declare the other scheme with WithStateScheme or list this one in SkipOnStateSchemes. Under path, also skips tests that validate")
	flagDBEngine    = flag.String("systest.db-engine", "", "db engine for every test: pebble, leveldb, or in-memory (default: the --test_database_engine value, else in-memory). Skips tests that declare a different engine with WithDBEngine")

	flagMatrixArbOS  = flag.String("systest.matrix.arbos", "", "comma-separated ArbOS versions, e.g. 30,40,50. Runs each test once per version, in place of the test's own MatrixArbOS list. A test that declares its version with WithArbOS still runs once, on that version")
	flagMatrixStates = flag.String("systest.matrix.state-scheme", "", "comma-separated state schemes, e.g. hash,path. Runs each test once per scheme, in place of the test's own MatrixStateScheme list. A test that declares its scheme with WithStateScheme still runs once, on that scheme")
	flagMatrixDBs    = flag.String("systest.matrix.db-engine", "", "comma-separated db engines, e.g. pebble,leveldb. Runs each test once per engine, in place of the test's own MatrixDBEngine list. A test that declares its engine with WithDBEngine still runs once, on that engine")

	flagFollowerExec = flag.String("systest.follower-exec", "", "path to an arb-reth binary. Eligible tests run their follower's execution on arb-reth, with per-block parity checks. "+
		"A WithL1 test gains such a follower and weighs 3 instead of 2. Tests run without it when they are L2-only, change the genesis (including any set ArbOS version or ArbOS matrix, from the test or a flag), "+
		"use WithStakingValidation, pass WithMultiNode options or call it twice, or opt out with WithoutExternalFollower. The runner logs the reason")

	flagFlaky = flag.Bool("systest.flaky", false, "run only quarantined tests (name contains Flaky), which are skipped otherwise")

	flagDryRun = flag.Bool("systest.dry-run", false, "print each scheduled run with its weight, settings, and skip reason, then exit without running")

	flagTestTimeout = flag.Duration("systest.test-timeout", defaultTestTimeout, "time limit for each scenario, to stop a hang (0 = none). Keep it below go test's -timeout so a hang fails one test instead of the whole binary")
)

// parseCLI parses the command-line flags and returns the corresponding scheduleParams.
func parseCLI() scheduleParams {
	if !flag.Parsed() {
		flag.Parse()
	}
	p, err := buildCLIParams(
		*flagTests, *flagCategories, *flagArbOS, *flagStateScheme, *flagDBEngine,
		*flagMatrixArbOS, *flagMatrixStates, *flagMatrixDBs)
	if err != nil {
		panic(err.Error())
	}
	p.FollowerExec = *flagFollowerExec
	p.Quarantine = quarantineSkip
	if *flagFlaky {
		p.Quarantine = quarantineOnly
	}
	p.DefaultStateScheme = envDefaultScheme()
	return p
}

// buildCLIParams assembles and validates scheduleParams from raw flag values.
func buildCLIParams(tests, categories string, arbOS uint64, stateScheme, dbEngine, matrixArbOS, matrixStates, matrixDBs string) (scheduleParams, error) {
	p := scheduleParams{
		Tests:      splitSet(tests),
		Categories: splitSet(categories),
	}
	for pattern := range p.Tests {
		if _, err := path.Match(pattern, ""); err != nil {
			return p, fmt.Errorf("systest: invalid -systest.tests pattern %q: %w", pattern, err)
		}
	}
	if arbOS != 0 {
		p.ArbOS = containers.Some(arbOS)
	}
	if stateScheme != "" {
		s := StateScheme(stateScheme)
		if !s.Valid() {
			return p, fmt.Errorf("systest: invalid -systest.state-scheme %q", stateScheme)
		}
		p.StateScheme = containers.Some(s)
	}
	if dbEngine != "" {
		e := DBEngine(dbEngine)
		if !e.Valid() {
			return p, fmt.Errorf("systest: invalid -systest.db-engine %q", dbEngine)
		}
		p.DBEngine = containers.Some(e)
	}
	for _, s := range splitCSV(matrixArbOS) {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil || v == 0 {
			return p, fmt.Errorf("systest: invalid -systest.matrix.arbos value %q: must be a positive version", s)
		}
		if slices.Contains(p.MatrixArbOS, v) {
			return p, fmt.Errorf("systest: duplicate -systest.matrix.arbos value %d", v)
		}
		p.MatrixArbOS = append(p.MatrixArbOS, v)
	}
	for _, s := range splitCSV(matrixStates) {
		ss := StateScheme(s)
		if !ss.Valid() {
			return p, fmt.Errorf("systest: invalid -systest.matrix.state-scheme %q", s)
		}
		if slices.Contains(p.MatrixStates, ss) {
			return p, fmt.Errorf("systest: duplicate -systest.matrix.state-scheme value %q", s)
		}
		p.MatrixStates = append(p.MatrixStates, ss)
	}
	for _, s := range splitCSV(matrixDBs) {
		de := DBEngine(s)
		if !de.Valid() {
			return p, fmt.Errorf("systest: invalid -systest.matrix.db-engine %q", s)
		}
		if slices.Contains(p.MatrixDBs, de) {
			return p, fmt.Errorf("systest: duplicate -systest.matrix.db-engine value %q", s)
		}
		p.MatrixDBs = append(p.MatrixDBs, de)
	}
	return p, nil
}

func isDryRun() bool { return *flagDryRun }

// testTimeout is the default per-scenario wall-clock backstop, from
// -systest.test-timeout. A test's own WithTimeout overrides it; 0 means no deadline.
func testTimeout() time.Duration { return *flagTestTimeout }

// baseCapacity returns -systest.max-weight, or GOMAXPROCS if unset.
func baseCapacity() int {
	c := *flagMaxWeight
	if c <= 0 {
		c = runtime.GOMAXPROCS(0)
	}
	return c
}

func printDryRun(items []scheduledTest) {
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tWEIGHT\tARBOS\tSTATE\tDB\tL1\tCATEGORY\tNOTE")
	for _, it := range items {
		note := ""
		if it.SkipReason != "" {
			note = "SKIP: " + it.SkipReason
		} else if it.Spec.Exclusive {
			note = "exclusive"
		}
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			it.Spec.Name, it.Spec.Weight, dashIfNone(it.Spec.ArbOSVersion),
			dashIfNone(it.Spec.StateScheme), dashIfNone(it.Spec.DBEngine),
			l1Kind(it.Spec), it.Spec.Category, note)
	}
	w.Flush()
}

func l1Kind(spec Spec) string {
	switch {
	case spec.Topology == TopologyL2Only:
		return "-"
	case spec.InProcessL1:
		return "in-process"
	default:
		return "external"
	}
}

func dashIfNone[T any](o containers.Option[T]) string {
	if o.IsNone() {
		return "-"
	}
	return fmt.Sprint(o.Unwrap())
}

func splitCSV(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func splitSet(s string) map[string]bool {
	parts := splitCSV(s)
	if len(parts) == 0 {
		return nil
	}
	out := make(map[string]bool, len(parts))
	for _, p := range parts {
		out[p] = true
	}
	return out
}
