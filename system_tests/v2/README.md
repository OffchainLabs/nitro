# System tests v2

System tests v2 start real Nitro nodes in-process and run scenarios against
them. A scenario is a Go function that takes a `*systest.Env`, registered from a
suite package: any directory under `system_tests/v2/` other than `systest`, the
framework itself.

This file covers running and adding tests. The API, including every option's
conflicts and skips, is documented in the package: run
`go doc -all ./system_tests/v2/systest`.

## Prerequisites

```bash
make init-submodules   # on a fresh clone, before any other target
make contracts
make test-go-deps
```

`make test-go-deps` includes `make build-replay-env`, which block validation
needs, and the Stylus test programs. Tests on the published consensus machine
also need `make download-published-machine`, which downloads it from GitHub.

## The parent chain

Every test with a parent chain runs it as a separate process: the pinned
upstream geth for one preset in `l1-forks.json`, as v1 system tests do.
`make test-go-deps` builds it. `NITRO_TEST_L1_FORK` picks the preset and
`NITRO_TEST_L1_GETH` a binary of your own, as
[system_tests/README.md](../README.md) describes.
`WithL1` takes the parent chain's own settings as options.
`GenesisOverrides` changes the external L1's genesis chain config, such as a
fork time, and `RequireFork` skips a test on every other preset. `OverHTTP`
also serves the L1 over HTTP at `env.L1.HTTPEndpoint()`, for a process the
test starts.
The node option `ParentChainFaults` lets a scenario hold one node's
parent-chain transactions or fail its blob reads, through `h.ParentChainFaults()`.

## Running

Run from the repo root:

```bash
# List every scenario and how it would run, without running anything
go test -tags systest ./system_tests/v2/systest -run TestRunner -v -args -systest.dry-run

# Run one scenario
go test -tags systest ./system_tests/v2/systest -run TestRunner -v -timeout 30m \
  -args -systest.tests=Transfer

# Run every scenario
go test -tags systest ./system_tests/v2/systest -run TestRunner -count=1 -timeout 30m
```

`TestRunner` in `systest/runner_test.go` is the single entry point, and that
file needs `-tags systest`. Without the tag, the package runs only the
framework's unit tests. The `-systest.*` flags go after `-args`.

Choose scenarios with `-systest.tests`. Every run is named
`TestRunner/<Name>[/<cell>]`, so `-run` selects one too. A cell from the
test's own matrix option, such as `MatrixArbOS`, exists without a flag, unless
a `-systest.matrix.*` flag on the same axis replaces it. A cell from a
`-systest.matrix.*` flag exists only under that flag.
Pass `-timeout 30m` or more. Each scenario has a 10-minute limit, which is
also `go test`'s default for the whole binary.

To rerun a CI failure such as `TestRunner/BlockDifficulty/arbos10/path`, copy
the flags from the command the job's log prints, including any test-binary
flags after `--`, and select the run by its full name:

```bash
go test -tags systest ./system_tests/v2/systest -run 'TestRunner/<Name>/<cell>$' -v -timeout 30m \
  -args <the job's -systest flags> -systest.tests=<Name>
```

A test that uses Redis gets an in-process miniredis, whose TTLs never expire on
their own. To match CI, start a Redis server and end the `-args` with
`-- --test_redis redis://localhost:6379/0`.

| Flag | Effect |
|---|---|
| `-systest.tests` | Comma-separated glob patterns matched against test names. |
| `-systest.state-scheme` | Runs every test on `hash` or `path`. |
| `-systest.matrix.state-scheme` | Runs each test once per listed scheme, e.g. `hash,path`. |
| `-systest.matrix.validator` | Runs each test that validates once per listed validator, e.g. `jit,arbitrator`. |
| `-systest.dry-run` | Prints each scheduled run and why it would be skipped, then exits. |
| `-systest.flaky` | Runs only quarantined tests, which are skipped otherwise. |

`-args -h` lists every flag, with its default, its skips, and which tests
`-systest.follower-exec` applies to.

### Running one package from an IDE

Each suite package's `ide_test.go` has one plain Go test, `TestScenarios`, with
a subtest per run. It needs no build tag:

```bash
go test ./system_tests/v2/smoketest -run '^TestScenarios$' -v -count=1 -timeout 30m
go test ./system_tests/v2/smoketest -run '^TestScenarios$/^Transfer$' -v -count=1 -timeout 30m
```

A test's registered options, including its matrix and validation, still
apply. `TestScenarios` ignores every `-systest.*` flag except
`-systest.test-timeout`. It skips itself when `CI` is set.

### What CI runs

CI runs `TestRunner` in these jobs, each a mode of
`.github/workflows/_go-tests.yml`:

| Job | Runs |
|---|---|
| `systest` | Every scenario on `hash` and `path`, against a Redis server. A second step runs them with consensus and execution talking over RPC. |
| `systest-race` | Every scenario under `-race` on `hash`. |
| `flaky` | Quarantined tests only, from the scheduled Quarantine CI workflow on `master`. |
| `systest-reth` | The scenarios the job names, with an `arb-reth` follower. |
| `systest-pebble` | Every scenario on the pebble DB engine, nightly only. |

A test's own pins and `SkipOn*` options apply in every job. Every job but
`flaky` also runs the framework's unit tests.

CI runs every job but `systest-pebble` and `flaky` on a pull request that
changes code. None of them blocks the pull request. The merge queue requires
the same jobs to pass, unless an identical tree already passed them on the
pull request.

To run one scenario under the race detector, as `systest-race` does:

```bash
go test -tags systest ./system_tests/v2/systest -run TestRunner -race -timeout 30m \
  -args -systest.tests=Transfer
```

### Logs and hangs

A test logs at info level by default. Pass a level after `--` at the end of
the `-args`, as an integer slog level where lower is more verbose:
`-- --test_loglevel=-4` logs at debug. CI passes `8`, which logs errors only.

When `go test` is about to hit its `-timeout`, the binary writes every
goroutine's stack to a `hang-dump-*.txt` file and prints its path to stderr.
The nodes' teardown, or an `env.Cleanup` function, that runs past its bound
writes the same kind of file and names it in the test's error. The files go in
`$NITRO_TEST_HANG_DUMP_DIR`, or the system temp directory when it's unset. CI
uploads them as the job's `<run>-hang-dumps` artifact. A scenario that times out writes no dump.
Neither does an `env.Go` goroutine still running at teardown.

## Adding tests

Each suite package covers one area of Nitro, named by its directory, such as
`arbos`, `batching`, `sequencer`, or `stylus`. Start a new package only when no
existing one fits. A helper that only one suite uses stays unexported in that
package. A helper goes in `systest` when a second suite needs it or when it
needs `Env` internals. A helper in `systest` follows the pitfalls in
[AGENTS.md](AGENTS.md#pitfalls).

Put the scenario in a plain `.go` file in the suite package that fits, not in
a `_test.go` file. Register it with `systest.Test` from the file's `init`
function. This example is trimmed from `smoketest/transfers.go`:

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

Options follow the scenario, as in
`systest.Test(testRunX, systest.WithL1(), systest.MinArbOS(40))`. The test's
name is the function's name without `testRun`, so the example registers
`Transfer`.

To run one function over a table of parameters, write a factory that returns
the scenario and register each case with `systest.TestCase`. A case is named
after the factory with the case name appended. This example, trimmed from
`smoketest/deployment.go`, registers `ContractDeploy0`, `ContractDeploy1`,
and `ContractDeploy1000`:

```go
func init() {
	for _, size := range []int{0, 1, 1000} {
		systest.TestCase(testRunContractDeploy, fmt.Sprint(size), deployCase{size: size})
	}
}
```

Pass `systest.Named("X")` to `systest.Test` to register one function twice, or
a closure that `TestCase` can't name.

A new suite package needs its own `ide_test.go` with these two lines:

```go
func TestMain(m *testing.M)      { systest.RunTestMain(m) }
func TestScenarios(t *testing.T) { systest.RunPackage(t) }
```

It also needs a blank import in `systest/suites_test.go`, or `TestRunner` never
sees it:

```go
_ "github.com/offchainlabs/nitro/system_tests/v2/<package>"
```

`go test ./system_tests/v2/systest -run TestSubpackagesAreImported` fails when
the import is missing.

`TestCIRunsEveryScenario` reads `.github/workflows` and fails when no CI job
runs a scenario, or runs it on one of the state schemes, DB engines, or ArbOS
versions some job asks for. A test's own pins and `SkipOn*` options don't
count. A test a job names for `-systest.follower-exec` must be able to take an
external follower. A test with `WithCategory` fails it unless some job names its
category in `-systest.categories`, as the v2 challenge step in `_go-tests.yml`
does for `challenge`.

Run `make fmt` and `make lint` before committing. Add a changelog fragment, as
the [root AGENTS.md](../../AGENTS.md#changelog-fragments) describes. A new
option documents its conflicts, panics, and non-obvious skips in its own doc
comment, where `go doc` shows them.

### Asserting a rejected transaction

`Send` fails the test when the node rejects the transaction. To assert a
rejection, send with `TrySend` and check the error it returns:

```go
env.ErrorContains(env.L2.TrySend(tx), core.ErrNonceTooHigh.Error())
```

`PrepareTx` has already advanced the sender's nonce. `TrySend` sets it back
after a refusal that leaves the nonce free, such as nonce too high, unless the
sender has prepared another transaction since.

A contract call through a Go binding estimates gas before it sends only when
`auth.GasLimit` is 0. A revert then comes back as the call's error, starting
with `execution reverted`. A call that sets the limit, as `ActivateWasmTx`
does, skips estimation. Its revert is mined, so check it with
`Reverts(tx, nil)`.

`Reverts` checks only that a mined transaction reverted. To check the revert
reason, pass its receipt to `arbutil.DetailTxError`, which replays the
transaction as a call:

```go
receipt := env.L2.Reverts(tx, nil)
env.ErrorContains(arbutil.DetailTxError(env.Ctx, env.L2.Client, tx, receipt), "reserved symbol")
```

### Validation

`WithSequencer(Validates())` runs block validation on the sequencer.
`WithFollower(Validates())` runs it on a follower.
`Stakes()` in place of `Validates()` runs a BOLD staker on the node, which
also validates. Its doc comment says what the harness checks after the scenario.
Validation runs on both state schemes. A path cell validates on the chain-tip
block recorder, though nitro refuses to run a validator on path in production.
The path cells catch chain-tip regressions before validators move off hashdb.
`ValidatesOnRequest()` connects a node to the valnode without a block validator,
and the scenario calls `ValidateMessage` or `ValidationInputsAt` itself.
`RecordBlockInputs` writes a block's validation inputs to a file when
`--recordBlockInputs.enable` is set after `--`.

### Changing a node's config

A test's nodes and their config are fixed once it builds. A follower declared
with `StartsLater()` boots when the scenario calls its `Start`. A running
node's config can't change. A test that needs a second config can do one of
these:

- Restart the node with the change, as `testRunRestartWithExecConfig` does,
  using `WithRestartableNode()` and a `RestartWith*Config` option.
- Register one scenario per config.

A config that reloads while the node runs gets a unit test instead. The test
hands the component a config-fetcher closure, as `broadcastclients_test.go`
does, then changes what the closure returns.

### Reaching a node's components

Use a handle method where one exists. For a component no method covers,
`h.Consensus()` returns the node's `*arbnode.Node` on every execution client,
as `batching/batch_poster.go` reads `env.L2.Consensus().BatchPoster`.

`h.Internals()` returns the node's geth stack and execution node. Its doc
comment says when a test that calls it needs `WithoutExternalFollower()`.

### ArbOS version

A test with no ArbOS option runs at `params.MaxDebugArbosVersionSupported`,
the newest version the node supports, unreleased ones included. The dry
run's `ARBOS` column shows `-` for that default. `-systest.arbos` overrides it
for those tests.

`MinArbOS` and `MaxArbOS` bound the versions a test supports. A test with no
pin and a `MaxArbOS` below the default runs at its ceiling. `WithArbOS` is for
an assertion that holds at one version only. `-systest.arbos` skips a test
whose pin or range excludes its version, and a `-systest.matrix.arbos` cell
outside a test's range skips.

### State scheme

A test with no state-scheme option runs on both `hash` and `path` in CI. Pin
`WithStateScheme(StateSchemeHash)` only when the behavior under test exists
only on hash, as in the recreate-state scenarios in `rpc/recreate_state.go`.
When one check expects different results on the two schemes, write one
scenario that reads `env.StateScheme()` for the expectation, not one scenario
per scheme.

### Quarantining a flaky test

A test whose name contains `Flaky` is quarantined. `TestRunner` skips it
unless `-systest.flaky` is set. With that flag, `TestRunner` runs only
quarantined tests. The scheduled Quarantine CI workflow runs them on `master`
and posts to Slack when one fails its first try and its rerun. PR CI and Merge
CI skip them. `TestScenarios` runs quarantined tests like any other.

To quarantine a test, end its name with `Flaky`: rename `testRunX` to
`testRunXFlaky`, or register it with `systest.Named("XFlaky")`. Remove the
suffix to take it out of quarantine. To run it locally, pass
`-args -systest.flaky -systest.tests=XFlaky`.

### Verifying a test

Verify a new scenario in order:

1. `go vet -tags systest ./system_tests/...`
2. The dry run with `-systest.tests=<Name>`, checking the weight, cells, and skips.
3. The package's `TestScenarios`, with `-run '^TestScenarios$/^<Name>$'`.
4. `TestRunner` with `-systest.tests=<Name>` under each job's flags in [What CI runs](#what-ci-runs), including the race detector.
