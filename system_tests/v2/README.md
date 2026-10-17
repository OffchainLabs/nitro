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
needs, and the Stylus test programs.

## The parent chain

Every test with a parent chain runs it as a separate process: the pinned
upstream geth for one preset in `l1-forks.json`, as v1 system tests do.
`make test-go-deps` builds it. `NITRO_TEST_L1_FORK` picks the preset and
`NITRO_TEST_L1_GETH` a binary of your own, as
[system_tests/README.md](../README.md) describes.
`WithL1GenesisOverrides` changes the external L1's genesis chain config, such
as a fork time, and `RequireL1Fork` skips a test on every other preset.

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

Choose scenarios with `-systest.tests`, not `-run`, because subtests are named
`TestRunner/worker-N/<Name>[/<cell>]` and the worker changes between runs.
Pass `-timeout 30m` or more. Each scenario has a 10-minute limit, which is
also `go test`'s default for the whole binary.

To rerun a CI failure such as `TestRunner/worker-3/Transfer/path`, pass the
name to `-systest.tests` and each suffix as the matching flag:
`-systest.tests=Transfer -systest.state-scheme=path`. A suffix like `arbos40`
becomes `-systest.arbos=40`. Some CI jobs add flags of their own, including
test-binary flags after `--`, and the job's log prints the command it ran.

A test that uses Redis gets an in-process miniredis, whose TTLs never expire on
their own. To match CI, start a Redis server and end the `-args` with
`-- --test_redis redis://localhost:6379/0`.

| Flag | Effect |
|---|---|
| `-systest.tests` | Comma-separated glob patterns matched against test names. |
| `-systest.state-scheme` | Runs every test on `hash` or `path`. |
| `-systest.matrix.state-scheme` | Runs each test once per listed scheme, e.g. `hash,path`. |
| `-systest.dry-run` | Prints each scheduled run and why it would be skipped, then exits. |
| `-systest.flaky` | Runs only quarantined tests, which are skipped otherwise. |

`-args -h` lists every flag, with its default, its skips, and which tests
`-systest.follower-exec` applies to.

### Running one group from an IDE

Each suite package's `ide_test.go` has a plain Go test per group of scenarios.
These need no build tag:

```bash
go test ./system_tests/v2/smoketest -run TestTransfers -v -count=1
go test ./system_tests/v2/smoketest -run 'TestTransfers/Transfer$' -v -count=1
```

A test's registered options, including its matrix and validation, still
apply. The wrappers ignore `-systest.tests`, `-systest.categories`,
`-systest.arbos`, `-systest.state-scheme`, `-systest.db-engine`, the
`-systest.matrix.*` flags, and `-systest.follower-exec`. The wrappers skip themselves when `CI` is set.

### What CI runs

CI runs `TestRunner` in these jobs, each a mode of
`.github/workflows/_go-tests.yml`:

| Job | Runs |
|---|---|
| `systest` | Every scenario on `hash` and `path`, against a Redis server. A second step runs them with consensus and execution talking over RPC. |
| `systest-race` | Every scenario under `-race` on `hash`. |
| `flaky` | Quarantined tests only. A failure doesn't fail the run. |
| `systest-reth` | The scenarios the job names, with an `arb-reth` follower. |
| `systest-pebble` | Every scenario on the pebble DB engine, nightly only. |

A test's own pins and `SkipOn*` options apply in every job. Every job but
`flaky` also runs the framework's unit tests.

CI runs every job but `systest-pebble` on a pull request that changes code.
None of them blocks the pull request. The merge queue requires the same jobs to
pass, except `flaky`, unless an identical tree already passed them on the pull
request.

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
a `_test.go` file. Register it with `systest.Test` in a package-level slice.
This example is trimmed from `smoketest/transfers.go`:

```go
var transferTests = []systest.Scenario{
	systest.Test(testRunTransfer),
	systest.Test(testRunSelfDestruct),
}

func testRunTransfer(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")

	tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	env.L2.SendTx(tx)
	env.L2.EnsureTxSucceeded(tx)

	bal2 := env.L2.BalanceAt(env.L2.Info.GetAddress("User2"))
	env.EqualBig(big.NewInt(1e12), bal2, "recipient balance")
}
```

Options follow the scenario, as in
`systest.Test(testRunX, systest.WithL1(), systest.MinArbOS(40))`. The test's
name is the function's name without `testRun`, so the example registers
`Transfer`. Use `systest.Named("X")` to register one function twice, or to
register a closure.

Scenarios built in a loop or by a shared helper register from `func init()`, as
the scenarios in `sequencer/pga_ordering.go` do, because `systest.Test` panics
once `TestRunner` has scheduled.

Then add the slice to the package's `ide_test.go`:

```go
func TestTransfers(t *testing.T) { systest.RunScenarios(t, transferTests) }
```

A new suite package needs its own `ide_test.go`, with a `TestMain` that calls
`systest.RunTestMain(m)`:

```go
func TestMain(m *testing.M) { systest.RunTestMain(m) }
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
external follower. No CI job passes `-systest.categories`, so a test with
`WithCategory` fails it.

Run `make fmt` and `make lint` before committing. Add a changelog fragment, as
the [root AGENTS.md](../../AGENTS.md#changelog-fragments) describes. A new
option documents its conflicts, panics, and non-obvious skips in its own doc
comment, where `go doc` shows them.

### Asserting a rejected transaction

`SendTx` fails the test when the node rejects the transaction. To assert a
rejection, send through the client and check the error, as
`testRunSequencerNonceTooHigh` does:

```go
err := env.L2.Client.SendTransaction(env.Ctx, tx)
env.ErrorContains(err, core.ErrNonceTooHigh.Error())
```

`PrepareTx` has already advanced the sender's nonce, so the rejected
transaction leaves a gap. Before the account sends again, set the nonce back
with `env.L2.Info.GetInfoWithPrivKey(<sender>).Nonce.Store(tx.Nonce())`.

A contract call through a Go binding estimates gas before it sends only when
`auth.GasLimit` is 0. A revert then comes back as the call's error, starting
with `execution reverted`. A call that sets the limit, as `ActivateWasmTx`
does, skips estimation. Its revert is mined, so check it with
`EnsureTxFailed`.

`EnsureTxFailed` checks only that a mined transaction reverted. To check the
revert reason, pass its receipt to `arbutil.DetailTxError`, which replays the
transaction as a call:

```go
receipt := env.L2.EnsureTxFailed(tx)
env.ErrorContains(arbutil.DetailTxError(env.Ctx, env.L2.Client, tx, receipt), "reserved symbol")
```

### Validation

`WithValidation()` runs block validation on the sequencer.
`FollowerValidates()`, passed to `WithMultiNode`, runs it on that follower.
Validation runs on both state schemes. A path cell validates on the chain-tip
block recorder, though nitro refuses to run a validator on path in production.
The path cells catch chain-tip regressions before validators move off hashdb.

### Changing a node's config

A test's nodes and their config are fixed once it builds. No follower starts
mid-scenario. A running node's config can't change. A test that needs a
second config can do one of these:

- Restart the node with the change, as `testRunRestartWithExecConfig` does,
  using `WithRestartableNode()` and a `RestartWith*Config` option.
- Register one scenario per config.

A config that reloads while the node runs gets a unit test instead. The test
hands the component a config-fetcher closure, as `broadcastclients_test.go`
does, then changes what the closure returns.

### ArbOS version

A test with no ArbOS option runs on the `arb-dev-test` chain's
`InitialArbOSVersion` in `cmd/chaininfo/arbitrum_chain_info.json`. The dry
run's `ARBOS` column shows `-` for that default. `-systest.arbos` overrides it
for those tests.

### Quarantining a flaky test

A test whose name contains `Flaky` is quarantined. `TestRunner` skips it
unless `-systest.flaky` is set. With that flag, `TestRunner` runs only
quarantined tests. CI runs them in its `flaky` job. A failure there doesn't
fail the run. The IDE wrappers run quarantined tests like any other.

To quarantine a test, end its name with `Flaky`: rename `testRunX` to
`testRunXFlaky`, or register it with `systest.Named("XFlaky")`. Remove the
suffix to take it out of quarantine. To run it locally, pass
`-args -systest.flaky -systest.tests=XFlaky`.

### Migrating a v1 test

Delete the v1 test in the commit that adds the scenario, and keep its name:
`TestX` becomes `testRunX`. Keep every assertion, config value, and
why-comment. Move helpers the deleted file shares with other v1 tests to where
they are used.

| v1 | v2 |
|---|---|
| `ctx`, `cancel`, `builder.Build(t)`, `cleanup()`, `t.Parallel()` | delete; use `env.Ctx` |
| `DefaultConfig(t, true)` | `WithL1()` |
| `builder.Build2ndNode(...)` | `WithMultiNode()`, `env.Follower()` |
| `builder.WithTakeOwnership(false)`, `builder.takeOwnership = false` | `WithoutChainOwner()` |
| `builder.L2Info.GenerateGenesisAccount(name, balance)` before `Build` | `WithGenesisAccount(name, balance)`; `Owner` and `Faucet` are already funded |
| `builder.execConfig`, `nodeConfig`, `chainConfig`, `l2StackConfig` | `WithExecConfigOverride`, `WithNodeConfigOverride`, `WithChainConfigOverride`, `WithStackConfigOverride` |
| `WithDelayBuffer`, `WithAnchoredGenesisAssertion`, a `MinimumAssertionPeriod` in `RollupStackConfig` | `WithRollupConfigOverride` |
| `WithArbOSVersion`, `RequireScheme`, `WithDatabase` | `WithArbOS`, `WithStateScheme`, `WithDBEngine` |
| `builder.L2Info`, `builder.L2.Client`, `builder.L1Info`, `builder.L1.Client` | `env.L2.Info`, `env.L2.Client`, `env.L1.Info`, `env.L1.Client` |
| `builder.L2.ConsensusNode`, `builder.L2.ExecNode` | `env.L2.Consensus`, `env.L2.ExecNode` |
| `GetDefaultTransactOpts(name, ctx)` | `env.L2.TransactOpts(name)` |
| `builder.L2.DeploySimple(t, auth)` | `localgen.DeploySimple(&auth, env.L2.Client)`, then `EnsureTxSucceeded(tx)` |
| `Require(t, err)`, `Fatal(t, ...)` | `env.Require(err)`, `env.True`, `env.ErrorContains`, … |
| goroutines using `t` | `env.Go`, `env.Group` |
| `t.Cleanup(fn)` | `env.Cleanup(fn)`, which runs before the nodes stop |
| a server started before `builder.Build(t)` and set in its config | `NewPreBuild`, then `WithPreBuild` and `Get` |
| `redisutil.CreateTestRedis` | `NewRedis`, or `StartRedis` inside a pre-build that sets the URL |
| `SeqCoordinator.Enable`, `initRedisForTest`, then `Build2ndNode` with its own `MyUrl` | `WithMultiNode(FollowerSequences())` and `WithSeqCoordinator` |

Then verify, in order:

1. `go vet -tags systest ./system_tests/...`
2. The dry run with `-systest.tests=<Name>`, checking the weight, cells, and skips.
3. The package's `ide_test.go` wrapper.
4. `TestRunner` with `-systest.tests=<Name>` under each job's flags in [What CI runs](#what-ci-runs), including the race detector.
