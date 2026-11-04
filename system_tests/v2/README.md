# System tests v2

System tests v2 start real Nitro nodes in-process and run tests against them.
This file uses three terms:

- A **scenario** is a Go function that takes a `*systest.Env`.
- A **test** is a scenario registered with a name and options. Tests live in
  suite packages. A suite package is any directory under `system_tests/v2/`
  except `systest`, which is the framework.
- A **run** is one execution of a test. A test with a [matrix](#matrix-flags)
  has one run per value. Each run has its own name, such as
  `TestRunner/Transfer/path`.

This file covers the basics of running and adding tests. The package docs cover
everything else. To read them, run `go doc -all ./system_tests/v2/systest`.

## Prerequisites

```bash
make init-submodules   # on a fresh clone, before any other target
make contracts
make test-go-deps
```

`make test-go-deps` builds everything the tests need, including the geth binary
that runs each parent chain. To pick another fork preset or geth binary, set
`NITRO_TEST_L1_FORK` or `NITRO_TEST_L1_GETH`, as
[system_tests/README.md](../README.md#running-a-test-against-a-given-l1-fork)
describes. A test with `WithPublishedMachine` also needs
`make download-published-machine`.

## Running

`TestRunner` runs every registered test. Run it from the repo root:

```text
go test -tags systest ./system_tests/v2/systest -run TestRunner [go test flags] \
  -args [-systest.* flags] [-- test binary flags]
```

For example:

```bash
# List every test and its runs, without running anything
go test -tags systest ./system_tests/v2/systest -run TestRunner -v -args -systest.dry-run

# Run one test
go test -tags systest ./system_tests/v2/systest -run TestRunner -v -timeout 30m \
  -args -systest.tests=Transfer

# Run every test
go test -tags systest ./system_tests/v2/systest -run TestRunner -count=1 -timeout 30m
```

### Flags

#### `go test` flags

These standard Go
[build](https://pkg.go.dev/cmd/go#hdr-Compile_packages_and_dependencies) and
[testing](https://pkg.go.dev/cmd/go#hdr-Testing_flags) flags matter here:

| Flag | What it does here |
|---|---|
| `-tags systest` | Required. Builds `TestRunner`. Without it, only the framework's unit tests run. |
| `-run` | Picks Go tests by name. `-run TestRunner` skips the framework's unit tests. |
| `-timeout` | Limits the whole test binary. The default is `10m`. `-systest.test-timeout` limits each run. |

#### `-systest.*` flags

| Flag | Default | What it does |
|---|---|---|
| `-systest.tests` | all tests | Runs the tests whose names match these comma-separated globs, such as `Transfer`. |
| `-systest.categories` | `default` | Runs the tests in these categories. `WithCategory` puts a test in a named category, such as `challenge`. Every other test is in `default`. |
| `-systest.dry-run` | off | Prints each run with its weight, nodes, settings, and skip reason, then exits. |
| `-systest.flaky` | off | Runs only [quarantined](#quarantining-a-flaky-test) tests. |
| `-systest.arbos` | each test's own | Runs every test at this ArbOS version. Skips a run whose [options](#how-flags-combine-with-a-tests-options) exclude this version. |
| `-systest.state-scheme` | `hash` | Runs every test on `hash` or `path`. Skips a run whose [options](#how-flags-combine-with-a-tests-options) exclude this scheme. |
| `-systest.db-engine` | `in-memory` | Runs every test on `pebble`, `leveldb`, or `in-memory`. Skips a run whose [options](#how-flags-combine-with-a-tests-options) exclude this engine. |
| `-systest.max-weight` | `GOMAXPROCS` | Limits the total weight of concurrent runs. A run weighs 1 to 4, depending on its nodes. |
| `-systest.test-timeout` | `10m` | Limits each run. `0` means no limit. Keep it at least 1m30s below `-timeout`. Otherwise a hung run stops the whole binary. |
| `-systest.follower-exec` | off | Runs each eligible test's follower on this `arb-reth` binary. `-args -h` says which tests are eligible. |

`-args -h` lists every `-systest.*` flag with its full description.

#### Matrix flags

A test sets its own matrix with an option such as `MatrixArbOS(10, 40)`, which
gives two runs: `TestRunner/<Name>/arbos10` and `TestRunner/<Name>/arbos40`.
Two matrices give one run per pair, such as `TestRunner/<Name>/arbos10/path`.

| Flag | Default | What it does |
|---|---|---|
| `-systest.matrix.arbos` | each test's own | Runs each test once per listed ArbOS version, such as `30,40,50`. |
| `-systest.matrix.state-scheme` | each test's own | Runs each test once per listed scheme, such as `hash,path`. |
| `-systest.matrix.db-engine` | each test's own | Runs each test once per listed engine, such as `pebble,leveldb`. |
| `-systest.matrix.validator` | each test's own | Runs each validating test once per listed validator, `jit` or `arbitrator`. |

#### How flags combine with a test's options

A matrix flag overrides a test's `Matrix*` option. A `With*` option, such as
`WithStateScheme`, fixes the value, and no flag changes it:

| The test declares | A matrix flag | A single-value flag such as `-systest.arbos` |
|---|---|---|
| Neither option | Adds a matrix | Sets the value |
| A `Matrix*` option | Overrides the matrix | Skips the runs with another value |
| A `With*` option | Has no effect. The test runs once. | Skips the test if the value differs |

#### Test binary flags

| Flag | Default | What it does |
|---|---|---|
| `--test_redis` | in-process miniredis | Connects Redis tests to this server. CI passes `redis://localhost:6379/0`. Unlike a real server, miniredis never expires keys. |
| `--test_loglevel` | info | Sets the log level as an integer slog level. `-4` is debug. CI passes `8`, which logs only errors. |

### Running one package from an IDE

`TestScenarios` runs one suite package's tests, with a subtest per run. It's in
each package's `ide_test.go` and needs no build tag:

```bash
go test ./system_tests/v2/smoketest -run '^TestScenarios$' -v -count=1 -timeout 30m
go test ./system_tests/v2/smoketest -run '^TestScenarios$/^Transfer$' -v -count=1 -timeout 30m
```

`TestScenarios` ignores every `-systest.*` flag except `-systest.test-timeout`.
Each test still runs with its own options, including its matrix. When the `CI`
environment variable is set, `TestScenarios` skips itself.

### What CI runs

CI runs `TestRunner` in these jobs from `.github/workflows/_go-tests.yml`:

| Job | Runs |
|---|---|
| `systest` | Every test on `hash` and `path`, against a Redis server. A second step runs them with consensus and execution talking over RPC. |
| `systest-race` | Every test under `-race` on `hash`. |
| `flaky` | Quarantined tests only, from the scheduled Quarantine CI workflow on `master`. |
| `systest-reth` | The tests the job names, with an `arb-reth` follower. |
| `systest-pebble` | Every test on the pebble DB engine, nightly only. |

### Rerunning a CI failure

To rerun a CI failure, copy the flags from the command in the job's log. Then
select the failed run with `-run`. Keep the [matrix flags](#matrix-flags).
Without them, the failed run may not exist locally.

This command reruns `TestRunner/BlockDifficulty/arbos10/path` from the
`systest` job:

```bash
go test -tags systest ./system_tests/v2/systest -v -count=1 -timeout 30m \
  -run 'TestRunner/BlockDifficulty/arbos10/path$' \
  -args -systest.tests=BlockDifficulty -systest.matrix.state-scheme=hash,path
```

`arbos10` comes from the test's own `MatrixArbOS`. `path` comes from the job's
`-systest.matrix.state-scheme` flag.

### Debugging a hang

Shortly before `go test` reaches its `-timeout`, the test binary writes every
goroutine's stack to a `hang-dump-*.txt` file and prints the file's path. The
files go in `$NITRO_TEST_HANG_DUMP_DIR`, or the system temp directory when it's
unset. CI uploads them as the job's `<run-name>-hang-dumps` artifact.

## Adding tests

Each suite package covers one area of Nitro, such as `arbos`, `batching`,
`sequencer`, or `stylus`. Add a test to the package that fits. Start a new
package only when none fits.

Write the scenario in a plain `.go` file, not a `_test.go` file. Register it
with `systest.Test` from the file's `init` function. This example is trimmed
from `smoketest/transfers.go`:

```go
func init() {
	systest.Test(testRunTransfer)
	systest.Test(testRunSelfDestruct)
}

func testRunTransfer(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")

	tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	env.L2.Send(tx)

	bal2 := env.L2.BalanceAt(env.L2.Info.GetAddress("User2"))
	env.EqualBig(big.NewInt(1e12), bal2, "recipient balance")
}
```

`systest.Test` names a test after its function, without the `testRun` prefix.
This example registers `Transfer` and `SelfDestruct`.

A scenario gets no `*testing.T`. `env` takes its place:

- `env.L2`, `env.L2Followers`, and `env.L1` are handles for the sequencer, the
  followers, and the parent chain. Each handle has its node's client and
  methods.
- `env.Require(err)`, `env.Equal`, and the other
  [assertions](#asserting-and-waiting) fail the run.
- `env.Ctx` ends at the run's time limit or first failure. Pass it to every
  call that takes a context.
- `env.Go` and `env.Group` run concurrent work.
- `env.Logf`, `env.TempDir`, and `env.Cleanup` replace the `testing.T` methods
  with the same names.

`go doc ./system_tests/v2/systest Env` lists the rest.

Options come after the scenario, as in
`systest.Test(testRunX, systest.WithL1(), systest.MinArbOS(40))`. A test starts
one L2 sequencer by default. `WithL1()` adds a parent chain, and
`WithFollower()` adds a follower. Options that need a parent chain, such as
`Validates()`, add one themselves.

To run one function over a table of parameters, write a factory that returns
the scenario. Register each case with `systest.TestCase`. This example, trimmed
from `smoketest/deployment.go`, registers `ContractDeploy0`, `ContractDeploy1`,
and `ContractDeploy1000`:

```go
func init() {
	for _, size := range []int{0, 1, 1000} {
		systest.TestCase(testRunContractDeploy, fmt.Sprint(size), deployCase{size: size})
	}
}
```

### Asserting and waiting

`env` has the common `testify/require` assertions as methods. `env.Require(err)`
is `require.NoError`:

```go
env.Require(err)
env.Equal(want, got, "recipient balance")
env.True(ok)
env.ErrorContains(err, "nonce too high")
```

A failed assertion fails the run and ends the goroutine that made it. It also
cancels `env.Ctx`, which stops the scenario's other goroutines and waits.

`Send` requires the transaction to succeed. To assert a rejection, check the
error `TrySend` returns. To assert a revert, use `env.RevertedWith` or
`env.L2.Reverts`. Their doc comments say which one fits.

Don't wait with a timer. `make lint` rejects `time.Sleep` and the other timer
calls. Wait for the condition instead. `Send`, for example, waits for the
receipt. `env.WaitFor` covers any condition that no other wait does.
[AGENTS.md](AGENTS.md#waiting) lists the waits by condition.

### Configuring a node

`WithNodeConfig(f)` changes every L2 node's config. To change one node, pass
`Config(f)` to `WithSequencer` or `WithFollower`.

Once a run builds its nodes, it can't add a node or change a node's config. To
test a second config, restart the node with `WithRestartableNode()` and a
`RestartWith*Config` option, or register one test per config.

### Reaching a node's components

Use a handle's client and methods first. When they don't cover what the
scenario needs, `Consensus()` returns the node's `*arbnode.Node`, and
`Internals()` returns its geth stack and execution node.

### Validation

Pass one of these options to `WithSequencer` or `WithFollower`, as in
`WithFollower(Validates())`. A node takes only one of them. Each one adds a
parent chain.

| Option | What the node runs | What the harness checks after the scenario passes |
|---|---|---|
| `Validates()` | A block validator | The node validated every block the scenario produced. |
| `Stakes()` | A BOLD staker, which also validates | The node validated every block the scenario produced, and the rollup has a staked assertion past genesis. |
| `ValidatesOnRequest()` | Only a connection to the validation node. The scenario calls `ValidateMessage` or `ValidationInputsAt` itself. | Nothing. |

The harness doesn't check that every staker posted, or that any assertion was
confirmed. A scenario about either has to check it itself.

### ArbOS version

A test with no ArbOS option runs at `params.MaxDebugArbosVersionSupported`.
That's the newest version the node supports, including unreleased ones.

Use `MinArbOS` and `MaxArbOS` to bound the versions a test supports. Use
`WithArbOS` only for an assertion that holds at one version alone.

### State scheme

The `systest` CI job runs each test on both `hash` and `path`. A local run uses
only `hash`. To run both locally, pass `-systest.matrix.state-scheme=hash,path`.

Pin a test to hash with `WithStateScheme(StateSchemeHash)` only when the
behavior under test is hash-specific, as in `rpc/recreate_state.go`. When a
check expects different results on each scheme, keep one test and pick the
expected result with `env.StateScheme()`.

### Quarantining a flaky test

To quarantine a flaky test, end its name with `Flaky`. Either rename `testRunX`
to `testRunXFlaky`, or register it with `systest.Named("XFlaky")`. Remove the
suffix to end the quarantine.

PR CI and Merge CI skip a quarantined test. The scheduled Quarantine CI
workflow runs quarantined tests on `master`. It posts to Slack when a test
fails both its first try and its rerun. To run one locally, pass
`-args -systest.flaky -systest.tests=XFlaky`.

### Adding a suite package

A new suite package needs its own `ide_test.go` with these two lines:

```go
func TestMain(m *testing.M)      { systest.RunTestMain(m) }
func TestScenarios(t *testing.T) { systest.RunPackage(t) }
```

It also needs a blank import in `systest/suites_test.go`. Without one,
`TestRunner` never sees the package:

```go
_ "github.com/offchainlabs/nitro/system_tests/v2/<package>"
```

### Verifying a test

Verify a new test in this order:

1. `make fmt` and `make lint`.
2. `go vet -tags systest ./system_tests/...`
3. `go test ./system_tests/v2/systest`, the framework's unit tests. They check
   that `systest/suites_test.go` imports every suite package and that CI runs
   every test.
4. The dry run with `-systest.tests=<Name>`. Check the weight, runs, and skips.
5. The package's `TestScenarios`, with `-run '^TestScenarios$/^<Name>$'`.
6. `TestRunner` with `-systest.tests=<Name>`, once with each CI job's flags from
   `_go-tests.yml`, including `-race`.

Add a changelog fragment, as the
[root AGENTS.md](../../AGENTS.md#changelog-fragments) describes.
