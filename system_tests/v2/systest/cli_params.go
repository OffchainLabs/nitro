// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"errors"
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
	testflag "github.com/offchainlabs/nitro/util/testhelpers/flag"
)

type cliFlags struct {
	tests, categories, stateScheme, dbEngine *string
	maxWeight                                *int
	arbOS                                    *uint64
	matrixArbOS, matrixStates, matrixDBs     *string
	matrixValidators, matrixExecClients      *string
	followerExec                             *string
	flaky, dryRun                            *bool
	testTimeout                              *time.Duration
}

var cli = registerFlags(flag.CommandLine)

// registerFlags takes the FlagSet so a test can parse a CI job's arguments with the definitions
// TestRunner uses.
func registerFlags(fs *flag.FlagSet) cliFlags {
	return cliFlags{
		tests:       fs.String("systest.tests", "", "comma-separated glob patterns matched against test names such as Transfer, not subtest paths (default: all). A pattern that matches no test panics"),
		categories:  fs.String("systest.categories", defaultCategory, "comma-separated categories to run. Tests without WithCategory are in the \"default\" category. Naming a category that has no tests panics"),
		maxWeight:   fs.Int("systest.max-weight", 0, "maximum total weight of the tests running at once (0 = GOMAXPROCS). A test weighs 1 to 4 depending on its topology. The limit rises if the heaviest scheduled test would not fit"),
		arbOS:       fs.Uint64("systest.arbos", 0, "ArbOS version for every test (0 = each test's default). Skips tests that declare a different version with WithArbOS or whose MinArbOS or MaxArbOS excludes this one"),
		stateScheme: fs.String("systest.state-scheme", "", "state scheme for every test, hash or path (default: hash). Skips tests that declare the other scheme with WithStateScheme or list this one in SkipOnStateSchemes"),
		dbEngine:    fs.String("systest.db-engine", "", "db engine for every test: pebble, leveldb, or in-memory (default: in-memory). Skips tests that declare a different engine with WithDBEngine"),

		matrixArbOS:  fs.String("systest.matrix.arbos", "", "comma-separated ArbOS versions, e.g. 30,40,50. Runs each test once per version, in place of the test's own MatrixArbOS list. A test that declares its version with WithArbOS still runs once, on that version"),
		matrixStates: fs.String("systest.matrix.state-scheme", "", "comma-separated state schemes, e.g. hash,path. Runs each test once per scheme, in place of the test's own MatrixStateScheme list. A test that declares its scheme with WithStateScheme still runs once, on that scheme"),
		matrixDBs:    fs.String("systest.matrix.db-engine", "", "comma-separated db engines, e.g. pebble,leveldb. Runs each test once per engine, in place of the test's own MatrixDBEngine list. A test that declares its engine with WithDBEngine still runs once, on that engine"),
		matrixValidators: fs.String("systest.matrix.validator", "", "comma-separated validators, jit or arbitrator. Runs each test that validates once per validator, in place of the test's own MatrixValidatorKind list. "+
			"A test that declares its validator with WithValidatorKind still runs once, on that validator, and a test that doesn't validate runs once"),
		matrixExecClients: fs.String("systest.matrix.exec-client", "", "comma-separated execution clients, geth or reth. Runs each test once per client, with its first follower on that client. "+
			"reth needs -systest.follower-exec, and defaults to reth alone when that flag is set. A test that arb-reth can't follow skips its reth run"),

		followerExec: fs.String("systest.follower-exec", "", "path to an arb-reth binary. Runs each test with its first follower's execution on arb-reth and per-block parity checks, in a run whose name ends in /reth. "+
			"Any other follower runs on in-process geth. "+
			"A ParentChainOnly first follower doesn't read the feed, so its blocks are checked only by WaitForFollowersSync and, up to the last posted batch, after the test. "+
			"A test with no follower gains a follower on arb-reth, and weighs 3 instead of 2 with a parent chain, or 2 instead of 1 without one. A test skips when it "+
			"declares a follower with any role but Config, ExecutionClientOnly, and ParentChainOnly, or opts out with WithoutExternalFollower. -systest.dry-run shows the reason. "+
			"arb-reth reads no Exec setting, so a Config hook that changes the first follower's Exec fails the build unless the test has WithoutExternalFollower. "+
			fmt.Sprintf("A reth run that sets no ArbOS version runs at %d, the newest arb-reth supports, and a reth run that starts at a later version, or declares UpgradesArbOS to one, skips", arbRethMaxArbOS)),

		flaky: fs.Bool("systest.flaky", false, "run only quarantined tests (name contains Flaky), which are skipped otherwise"),

		dryRun: fs.Bool("systest.dry-run", false, "print each scheduled run with its weight, nodes, settings, and skip reason, then exit without running"),

		testTimeout: fs.Duration("systest.test-timeout", defaultTestTimeout, fmt.Sprintf("time limit for each scenario, to stop a hang (0 = none, which also lifts the teardown bounds). Keep it at least %v below go test's -timeout so a hang fails one test instead of the whole binary", teardownMargin())),
	}
}

// parseCLI parses the command-line flags and returns the corresponding scheduleParams.
func parseCLI() scheduleParams {
	if !flag.Parsed() {
		flag.Parse()
	}
	if *testflag.StateSchemeFlag != "" {
		panic("systest: --test_state_scheme applies only to v1 system tests; pass -systest.state-scheme")
	}
	if *testflag.DatabaseEngineFlag != "" {
		panic("systest: --test_database_engine applies only to v1 system tests; pass -systest.db-engine")
	}
	p, err := cli.params()
	if err != nil {
		panic(err.Error())
	}
	return p
}

func (f cliFlags) params() (scheduleParams, error) {
	p, err := buildCLIParams(
		*f.tests, *f.categories, *f.arbOS, *f.stateScheme, *f.dbEngine,
		*f.matrixArbOS, *f.matrixStates, *f.matrixDBs, *f.matrixValidators)
	if err != nil {
		return p, err
	}
	p.FollowerExec = *f.followerExec
	if p.MatrixExecClients, err = parseExecClients(*f.matrixExecClients, p.FollowerExec); err != nil {
		return p, err
	}
	p.Quarantine = quarantineSkip
	if *f.flaky {
		p.Quarantine = quarantineOnly
	}
	return p, nil
}

// buildCLIParams assembles and validates scheduleParams from raw flag values.
func buildCLIParams(tests, categories string, arbOS uint64, stateScheme, dbEngine, matrixArbOS, matrixStates, matrixDBs, matrixValidators string) (scheduleParams, error) {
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
	for _, s := range splitCSV(matrixValidators) {
		k := ValidatorKind(s)
		if !k.Valid() {
			return p, fmt.Errorf("systest: invalid -systest.matrix.validator %q", s)
		}
		if slices.Contains(p.MatrixValidators, k) {
			return p, fmt.Errorf("systest: duplicate -systest.matrix.validator value %q", s)
		}
		p.MatrixValidators = append(p.MatrixValidators, k)
	}
	return p, nil
}

func parseExecClients(list, followerExec string) ([]execClient, error) {
	var out []execClient
	for _, s := range splitCSV(list) {
		c := execClient(s)
		if !c.Valid() {
			return nil, fmt.Errorf("systest: invalid -systest.matrix.exec-client %q", s)
		}
		if slices.Contains(out, c) {
			return nil, fmt.Errorf("systest: duplicate -systest.matrix.exec-client value %q", s)
		}
		if c == execClientReth && followerExec == "" {
			return nil, errors.New("systest: -systest.matrix.exec-client=reth needs -systest.follower-exec")
		}
		out = append(out, c)
	}
	return out, nil
}

func isDryRun() bool { return *cli.dryRun }

// testTimeout is the default per-scenario wall-clock backstop, from
// -systest.test-timeout. A test's own WithTimeout overrides it; 0 means no deadline.
func testTimeout() time.Duration { return *cli.testTimeout }

// baseCapacity returns -systest.max-weight, or GOMAXPROCS if unset.
func baseCapacity() int {
	c := *cli.maxWeight
	if c <= 0 {
		c = runtime.GOMAXPROCS(0)
	}
	return c
}

func printDryRun(items []scheduledTest) {
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tWEIGHT\tNODES\tARBOS\tSTATE\tDB\tVALIDATOR\tCATEGORY\tNOTE")
	for _, it := range items {
		note := ""
		if it.SkipReason != "" {
			note = "SKIP: " + it.SkipReason
		} else if it.Spec.Exclusive {
			note = "exclusive"
		}
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			it.Spec.Name, it.Spec.Weight, nodesColumn(it), dashIfNone(it.Spec.ArbOSVersion),
			dashIfNone(it.Spec.StateScheme), dashIfNone(it.Spec.DBEngine), dashIfNone(it.Spec.validator),
			it.Spec.Category, note)
	}
	w.Flush()
}

// nodesColumn lists the nodes a run builds, declared or implied, such as
// "l1 seq(validates) follower(stakes) l3".
func nodesColumn(it scheduledTest) string {
	var nodes []string
	if it.Spec.parentChain {
		nodes = append(nodes, "l1")
	}
	seqRoles := validationRoles(it.overrides.Sequencer)
	if it.overrides.Sequencer.parentChainFaults {
		seqRoles = append(seqRoles, "parent-chain-faults")
	}
	nodes = append(nodes, "seq"+roleSuffix(seqRoles))
	for i, fp := range followersFor(it.overrides) {
		var roles []string
		if isExternalFollower(it.Spec, i) {
			roles = append(roles, "external")
		} else {
			roles = validationRoles(fp.spec)
			if fp.spec.sequences {
				roles = append(roles, "sequences")
			}
			if fp.spec.startsLater {
				roles = append(roles, "starts-later")
			}
			if fp.spec.expectsFatal {
				roles = append(roles, "expects-fatal")
			}
		}
		if fp.spec.execClientOnly {
			roles = append(roles, "exec-client-only")
		}
		if fp.spec.parentChainOnly {
			roles = append(roles, "parent-chain-only")
		}
		if fp.spec.parentChainFaults {
			roles = append(roles, "parent-chain-faults")
		}
		nodes = append(nodes, "follower"+roleSuffix(roles))
	}
	if it.Spec.L3 {
		nodes = append(nodes, "l3")
		for range it.overrides.L3Followers {
			nodes = append(nodes, "l3-follower")
		}
	}
	return strings.Join(nodes, " ")
}

// validationRoles prints a staking node as stakes alone, because Stakes implies
// Validates.
func validationRoles(s nodeSpec) []string {
	switch {
	case s.stakes:
		return []string{"stakes"}
	case s.validates:
		return []string{"validates"}
	case s.validatesOnRequest:
		return []string{"validates-on-request"}
	}
	return nil
}

func roleSuffix(roles []string) string {
	if len(roles) == 0 {
		return ""
	}
	return "(" + strings.Join(roles, ",") + ")"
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
