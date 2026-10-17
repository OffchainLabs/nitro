// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/util/containers"
)

type ciJob struct {
	name   string
	params scheduleParams
	race   bool
}

func newCIJob(name string, systestArgs []string, scheme StateScheme, race bool) (ciJob, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := registerFlags(fs)
	if err := fs.Parse(systestArgs); err != nil {
		return ciJob{}, fmt.Errorf("%s: --systest-args: %w", name, err)
	}
	if !scheme.Valid() {
		return ciJob{}, fmt.Errorf("%s: invalid --test_state_scheme %q", name, scheme)
	}
	p, err := f.params(containers.Some(scheme))
	if err != nil {
		return ciJob{}, fmt.Errorf("%s: %w", name, err)
	}
	return ciJob{name: name, params: p, race: race}, nil
}

type workflow struct {
	Jobs map[string]struct {
		Uses     string
		With     map[string]any
		Strategy struct{ Matrix map[string]any }
		Steps    []struct{ Name, If, Run string }
	}
}

var (
	githubExpr   = regexp.MustCompile(`\$\{\{[^}]*\}\}`)
	testModeExpr = regexp.MustCompile(`^\$\{\{\s*matrix\.test-mode\s*==\s*'([^']+)'\s*\}\}$`)
	inputExpr    = regexp.MustCompile(`^inputs\.([\w-]+)$`)
)

// ciJobs returns the TestRunner steps of _go-tests.yml in dir whose input some workflow calling
// _go-tests.yml enables.
func ciJobs(dir string) ([]ciJob, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.yml"))
	if err != nil {
		return nil, err
	}
	enabled := map[string]bool{}
	var goTests *workflow
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var wf workflow
		if err := yaml.Unmarshal(raw, &wf); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		if filepath.Base(p) == "_go-tests.yml" {
			goTests = &wf
		}
		for _, job := range wf.Jobs {
			if path.Base(job.Uses) != "_go-tests.yml" {
				continue
			}
			modes, _ := job.Strategy.Matrix["test-mode"].([]any)
			for input, v := range job.With {
				switch v := v.(type) {
				case bool:
					enabled[input] = enabled[input] || v
				case string:
					if m := testModeExpr.FindStringSubmatch(v); m != nil && slices.Contains(modes, any(m[1])) {
						enabled[input] = true
					}
				}
			}
		}
	}
	if goTests == nil {
		return nil, fmt.Errorf("no _go-tests.yml in %s", dir)
	}
	var jobs []ciJob
	for _, job := range goTests.Jobs {
		for _, step := range job.Steps {
			j, ok, err := stepJob(step.Name, step.If, step.Run, enabled)
			if err != nil {
				return nil, err
			}
			if ok {
				jobs = append(jobs, j)
			}
		}
	}
	return jobs, nil
}

// stepJob reads a gotestsum.sh step. ok is false for a step that never runs TestRunner.
func stepJob(name, cond, run string, enabled map[string]bool) (job ciJob, ok bool, err error) {
	run = githubExpr.ReplaceAllString(run, "GITHUB_EXPR")
	words := strings.Fields(run)
	if len(words) == 0 || !strings.HasSuffix(strings.Trim(words[0], `"'`), "gotestsum.sh") {
		return ciJob{}, false, nil
	}
	args, err := shellFields(run)
	if err != nil {
		return ciJob{}, false, fmt.Errorf("%s: %w", name, err)
	}
	i := slices.Index(args, "--tags")
	if i < 0 || i+1 == len(args) || !slices.Contains(splitCSV(args[i+1]), "systest") {
		return ciJob{}, false, nil
	}
	if cond != "" {
		m := inputExpr.FindStringSubmatch(cond)
		if m == nil {
			return ciJob{}, false, fmt.Errorf("%s: unmodeled step condition %q", name, cond)
		}
		if !enabled[m[1]] {
			return ciJob{}, false, nil
		}
	}
	var systestArgs []string
	scheme, race, runPattern := StateSchemeHash, false, ""
	for i := 1; i < len(args); i++ {
		a := args[i]
		value := func() (string, error) {
			if i+1 == len(args) {
				return "", fmt.Errorf("%s: %s has no value", name, a)
			}
			i++
			return args[i], nil
		}
		var v string
		switch a {
		case "$COVER", "--no-rerun", "--consensus_execution_in_same_process_use_rpc":
		case "--race":
			race = true
		case "--tags", "--packages", "--timeout", "--coverprofile", "--junitfile", "--test_redis":
			_, err = value()
		case "--systest-args":
			v, err = value()
			systestArgs = strings.Fields(v)
		case "--test_state_scheme":
			v, err = value()
			scheme = StateScheme(v)
		case "--run":
			runPattern, err = value()
		default:
			// A gotestsum.sh flag this parser doesn't model could change what the step schedules.
			err = fmt.Errorf("%s: unmodeled gotestsum.sh argument %q", name, a)
		}
		if err != nil {
			return ciJob{}, false, err
		}
	}
	if runPattern != "" {
		re, err := regexp.Compile(runPattern)
		if err != nil {
			return ciJob{}, false, fmt.Errorf("%s: --run: %w", name, err)
		}
		if !re.MatchString("TestRunner") {
			return ciJob{}, false, nil
		}
	}
	job, err = newCIJob(name, systestArgs, scheme, race)
	return job, err == nil, err
}

// shellFields splits s at unquoted whitespace and strips single and double quotes. It expands
// nothing and doesn't handle backslash escapes.
func shellFields(s string) ([]string, error) {
	var out []string
	var word strings.Builder
	inWord := false
	var quote rune
	for _, r := range s {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			word.WriteRune(r)
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if inWord {
				out = append(out, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, errors.New("unterminated quote")
	}
	if inWord {
		out = append(out, word.String())
	}
	return out, nil
}

// scheduleJob schedules the registry as job's TestRunner would, and returns a schedule panic as an
// error.
func scheduleJob(job ciJob) (items []scheduledTest, err error) {
	savedFrozen, savedRace := registry.frozen.Load(), raceEnabled
	raceEnabled = job.race
	defer func() {
		registry.frozen.Store(savedFrozen)
		raceEnabled = savedRace
		if r := recover(); r != nil {
			err = fmt.Errorf("schedule panicked: %v", r)
		}
	}()
	return schedule(job.params), nil
}

const externalFollower = "an external follower"

// ciCoverageFindings lists each scenario no job runs, and each state scheme, DB engine, ArbOS
// version, or external follower a job asks of a scenario that no job runs it with. A skip from the
// test's own SkipOnStateSchemes, SkipOnRace, WithoutExternalFollower, or Flaky name asks nothing.
func ciCoverageFindings(jobs []ciJob) []string {
	builders := map[string]*builder{}
	for _, b := range registrySnapshot() {
		builders[b.name] = b
	}
	type cell struct{ scenario, value string }
	var findings []string
	ran := map[string]bool{}
	skips := map[string][]string{}
	covered := map[cell]bool{}
	missed := map[cell][]string{}
	for _, job := range jobs {
		wantsFollower := job.params.FollowerExec != "" && len(job.params.Tests) > 0
		items, err := scheduleJob(job)
		if err != nil {
			findings = append(findings, fmt.Sprintf("%s: %v", job.name, err))
			continue
		}
		for _, it := range items {
			name, _, _ := strings.Cut(it.Spec.Name, "/")
			b := builders[name]
			values := []string{
				"state-scheme=" + dashIfNone(it.Spec.StateScheme),
				"db-engine=" + string(it.Spec.DBEngine.UnwrapOr("default")),
				fmt.Sprintf("arbos=%d", it.Spec.ArbOSVersion.UnwrapOr(defaultArbOSVersion())),
			}
			askFollower := wantsFollower && !b.skipExternalFollower
			follower := cell{name, externalFollower}
			if it.SkipReason == "" {
				ran[name] = true
				for _, v := range values {
					covered[cell{name, v}] = true
				}
				if it.Spec.FollowerExec != "" {
					covered[follower] = true
				} else if askFollower {
					missed[follower] = append(missed[follower], job.name+": "+b.followerExecEligible(job.params))
				}
				continue
			}
			reason := job.name + ": " + it.SkipReason
			skips[name] = append(skips[name], reason)
			if it.OptedOut {
				continue
			}
			if askFollower {
				values = append(values, externalFollower)
			}
			for _, v := range values {
				c := cell{name, v}
				missed[c] = append(missed[c], reason)
			}
		}
	}
	for name := range builders {
		if !ran[name] {
			findings = append(findings, fmt.Sprintf("%s: no CI job runs it (%s)", name, joinReasons(skips[name])))
		}
	}
	for c, reasons := range missed {
		if ran[c.scenario] && !covered[c] {
			findings = append(findings, fmt.Sprintf("%s: no CI job runs it with %s (%s)", c.scenario, c.value, joinReasons(reasons)))
		}
	}
	sort.Strings(findings)
	return findings
}

func joinReasons(reasons []string) string {
	if len(reasons) == 0 {
		return "no job schedules it"
	}
	slices.Sort(reasons)
	return strings.Join(slices.Compact(reasons), "; ")
}

// CheckCICoverage fails t once per ciCoverageFindings line for the workflows under dir. It's
// exported for suites_test.go, which imports every suite package and so registers every scenario.
func CheckCICoverage(t *testing.T, dir string) {
	t.Helper()
	// CI runs only the default L1 preset (see _l1-forks.yml), never one exported locally.
	t.Setenv("NITRO_TEST_L1_FORK", "")
	jobs, err := ciJobs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) == 0 {
		t.Fatalf("no workflow under %s runs TestRunner", dir)
	}
	for _, f := range ciCoverageFindings(jobs) {
		t.Error(f)
	}
}

func TestCIJobsReadsEnabledTestRunnerSteps(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "_go-tests.yml"), `
jobs:
  go-tests:
    steps:
      - name: v1
        if: inputs.run-defaults
        run: >-
          gotestsum.sh --tags cionly --skip Foo
      - name: main
        if: inputs.run-systest
        run: >-
          ${{ github.workspace }}/gotestsum.sh --tags systest $COVER
          --systest-args '-systest.matrix.state-scheme=hash,path'
      - name: race
        if: inputs.run-systest
        run: >-
          gotestsum.sh --tags systest --race --test_state_scheme path
      - name: reth
        if: inputs.run-systest
        run: >-
          gotestsum.sh --tags systest
          --systest-args '-systest.follower-exec=${{ github.workspace }}/arb-reth'
      - name: disabled
        if: inputs.run-nightly
        run: >-
          gotestsum.sh --tags systest
      - name: other test
        if: inputs.run-systest
        run: >-
          gotestsum.sh --tags systest --run '^TestOther$'
      - name: unconditional
        run: >-
          gotestsum.sh --tags systest
      - name: script
        if: inputs.run-systest
        run: echo don\'t parse
`)
	writeFile(t, filepath.Join(dir, "suite.yml"), `
jobs:
  main:
    strategy:
      matrix:
        test-mode: [systest]
    uses: ./.github/workflows/_go-tests.yml
    with:
      run-systest: ${{ matrix.test-mode == 'systest' }}
      run-nightly: ${{ matrix.test-mode == 'nightly' }}
      run-defaults: true
`)
	jobs, err := ciJobs(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, j := range jobs {
		names = append(names, j.name)
	}
	if !slices.Equal(names, []string{"main", "race", "reth", "unconditional"}) {
		t.Fatalf("jobs %v, want main, race, reth, unconditional", names)
	}
	if !slices.Equal(jobs[0].params.MatrixStates, []StateScheme{StateSchemeHash, StateSchemePath}) {
		t.Errorf("main matrix %v", jobs[0].params.MatrixStates)
	}
	if !jobs[1].race || jobs[1].params.DefaultStateScheme.UnwrapOr("") != StateSchemePath {
		t.Errorf("race job %+v", jobs[1])
	}
	if jobs[2].params.FollowerExec != "GITHUB_EXPR/arb-reth" {
		t.Errorf("reth follower %q", jobs[2].params.FollowerExec)
	}
}

func TestCIJobsRejectsUnmodeledArgument(t *testing.T) {
	_, _, err := stepJob("step", "inputs.run", "gotestsum.sh --tags systest --skip Foo", map[string]bool{"run": true})
	if err == nil || !strings.Contains(err.Error(), `unmodeled gotestsum.sh argument "--skip"`) {
		t.Fatalf("err %v", err)
	}
}

func TestCICoverageFindings(t *testing.T) {
	job := func(name string, race bool, args ...string) ciJob {
		j, err := newCIJob(name, args, StateSchemeHash, race)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	main := job("main", false, "-systest.matrix.state-scheme=hash,path")
	race := job("race", true)
	flaky := job("flaky", false, "-systest.flaky")
	reth := job("reth", false, "-systest.tests=Reth*", "-systest.follower-exec=arb-reth")
	future := defaultArbOSVersion() + 1
	cases := []struct {
		name  string
		tests []*builder
		jobs  []ciJob
		want  []string
	}{
		{
			name:  "matrix cell excluded by MaxArbOS",
			tests: []*builder{registered("Capped", MatrixArbOS(30, 40), MaxArbOS(30))},
			jobs:  []ciJob{main},
			want:  []string{"Capped: no CI job runs it with arbos=40 (main: requires ArbOS<=30, got 40)"},
		},
		{
			name:  "MinArbOS above the default",
			tests: []*builder{registered("Future", MinArbOS(future))},
			jobs:  []ciJob{main},
			want:  []string{fmt.Sprintf("Future: no CI job runs it (main: requires ArbOS>=%d, got %d)", future, future-1)},
		},
		{
			name:  "category no job enables",
			tests: []*builder{registered("Challenge", WithCategory("challenge"))},
			jobs:  []ciJob{main},
			want:  []string{`Challenge: no CI job runs it (main: category "challenge" not enabled)`},
		},
		{
			name:  "pin and SkipOnStateSchemes",
			tests: []*builder{registered("Hashed", WithStateScheme(StateSchemeHash)), registered("NoPath", SkipOnStateSchemes(StateSchemePath))},
			jobs:  []ciJob{main},
		},
		{
			name:  "every run opted out",
			tests: []*builder{registered("NoScheme", SkipOnStateSchemes(StateSchemeHash, StateSchemePath))},
			jobs:  []ciJob{main},
			want:  []string{`NoScheme: no CI job runs it (main: incompatible with state scheme "hash"; main: incompatible with state scheme "path")`},
		},
		{
			name:  "quarantine with a flaky job",
			tests: []*builder{registered("XFlaky")},
			jobs:  []ciJob{main, flaky},
		},
		{
			name:  "quarantine without a flaky job",
			tests: []*builder{registered("XFlaky")},
			jobs:  []ciJob{main},
			want:  []string{"XFlaky: no CI job runs it (main: quarantined as flaky; runs with -systest.flaky)"},
		},
		{
			name:  "SkipOnRace",
			tests: []*builder{registered("Racy", SkipOnRace())},
			jobs:  []ciJob{main, race},
		},
		{
			name: "external follower",
			tests: []*builder{
				registered("RethPlain", WithL1()),
				registered("RethOverride", WithL1(), WithChainConfigOverride(func(*params.ChainConfig) {})),
				registered("RethOptOut", WithL1(), WithoutExternalFollower()),
			},
			jobs: []ciJob{main, reth},
			want: []string{"RethOverride: no CI job runs it with an external follower (reth: chain config override changes the genesis)"},
		},
		{
			name:  "follower job that names no test",
			tests: []*builder{registered("L2Only")},
			jobs:  []ciJob{job("all", false, "-systest.follower-exec=arb-reth")},
		},
		{
			name:  "renamed test in a job's filter",
			tests: []*builder{registered("Kept")},
			jobs:  []ciJob{main, reth},
			want:  []string{`reth: schedule panicked: systest: tests pattern "Reth*" matched no registered test`},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stubRegistry(t, c.tests...)
			if got := ciCoverageFindings(c.jobs); !slices.Equal(got, c.want) {
				t.Errorf("findings\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(c.want, "\n"))
			}
		})
	}
}

func registered(name string, opts ...TestOption) *builder {
	b := newBuilder()
	b.name = name
	for _, o := range opts {
		o(b)
	}
	return b
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}
