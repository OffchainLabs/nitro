# AGENTS.md

Read [README.md](README.md) first for running and adding tests, and `go doc -all ./system_tests/v2/systest` for the API and each option's rules.

## Layout

- `systest/`: the harness. Registry `register.go`, options `option.go`, matrix `matrix.go`, pool `pool.go`, node builds `build_*.go`, `Env` and handles `env.go` and `handles.go`, polling `wait.go`, validation `validation.go`, Stylus helpers `stylus.go`, package doc `doc.go`.
- Other directories are suite packages: scenarios in plain `.go` files (never `_test.go`), registered from `init`, plus one `ide_test.go` whose `TestScenarios` calls `RunPackage`.
- `systest/runner_test.go` (package `systest_test`, tag `systest`) defines `TestRunner`. `systest/suites_test.go` blank-imports every suite package and defines `TestCIRunsEveryScenario`.
- `system_tests/test_info.go` is v1 code that v2 uses for `Info`. Changes there affect v1.

## Entry points

- `systest.Test`: registers at package init. Panics on conflicting options, duplicate names, or late calls.
- `Run(t)`: called only by `TestRunner`. Applies `-systest.*` flags, schedules, runs in a weighted parallel pool.
- `systest.TestCase`: registers one case of a parameterized scenario, named after its factory plus the case name.
- `RunPackage(t)`: the IDE entry point in each `ide_test.go`. It uses the runner's schedule, runs the package's tests sequentially, and skips when `CI` is set. The README says which settings still apply.
- `RunTestMain(m)`: required `TestMain` body. Shuts down the follower processes and the shared validation nodes. It leaves the validation nodes and the follower process running after an abandoned teardown, which may still use them.

## Waiting

Never wait with a timer or a hand-rolled retry loop. Under `system_tests/v2/`, `make lint` rejects `time.Sleep`, `time.After`, and the other timer calls `.golangci.yml` lists for forbidigo. Every wait below stops when `env.Ctx` ends, at the scenario timeout or the first failure.

| Condition | Use |
|---|---|
| Tx succeeded / reverted | `Send`, `Succeeds`, `Reverts` |
| Receipt without checks | `WaitForReceipt(tx.Hash())` |
| Tx never included | `RequireNoReceipt` |
| A condition stays false for a whole interval | `env.Never(desc, d, cond)`. Fails if `cond` turns true within `d`, or if `env.Ctx` ends first. Polling can miss a brief change, so have `cond` read a flag the test sets when the event happens. |
| The sequencer finished with every tx it received, before a negative assertion | `WaitForSequencerQuiescent()` |
| n txs in a paused sequencer's queue | `WaitForSequencerQueue(n)` |
| State no other wait in this table covers | `env.WaitFor(desc, fn, wake...)`. Pass a `changefeed.Feed` channel the test's own component notifies. |
| Needs L1 blocks (confirmations, one contract's storage) | `env.WaitForL1State(desc, fn)`. It wakes on each L1 head and mines five empty L1 blocks on every backoff tick after the first. The dev L1 mines only on demand, so `env.WaitFor` times out here. |
| A node has read at least n batches, the last one matching the parent chain | `WaitForBatchCount(n)` |
| A node has read at least n delayed messages, the last one matching the parent chain | `WaitForDelayedCount(n)` |
| A node has stored at least n messages | `WaitForMessageCount(n)`. After a parent-chain reorg, wait on `WaitForBatchCount` first. |
| A node has read the batch holding message i | `WaitForBatchContaining(i)` |
| A node has read parent-chain block n, before reading its parent-chain state | `WaitForParentHead(n)` |
| A node has executed block n | `WaitForBlock(n)`, which returns block n's header |
| A node has executed n delayed messages | `WaitForDelayedMessagesRead(n)`, which returns the first header to have read them all. It mines parent-chain blocks, because the delayed sequencer waits for finality. |
| A chain holds a log matching a filter, from `FromBlock` on | `WaitForEvent(q)`. On `env.L1` it mines blocks while nothing matches. |
| A follower's expected fatal, such as a halt on a batch it can't read | `ExpectsFatal()` on the follower, then `WaitForFatal()` |
| Followers caught up | `env.WaitForFollowersSync()` |
| A sequencer holds the coordinator's lockout | `env.WaitForChosenSequencer(h)` |
| Delayed inbox | `env.SendSignedTxViaL1`, or `env.PostSignedTxToDelayedInbox` then `env.L1.WaitForDelayBlocks()` |
| L1 blocks | `env.L1.AdvanceBlocks(n)` commits n empty blocks |
| L1 timestamp | `env.L1.AdvanceTime(d)` |
| The wall clock passes t, for a component no control reaches | `env.WaitForWallClock(t)` |
| Concurrent workers | `env.Group()`, then `Wait()` |
| A log line | `WithLogCapture(level)`, then `env.WaitForLog(pattern)`, or `env.LogCursor().WaitForLog(pattern)` for a line after a given point |

A timer is allowed only in these cases, each with `//nolint:forbidigo // <why>` on its line:

- A delay the test injects as its input, such as the jitter in `testRunSequencerParallelNonces` that interleaves concurrent senders. Never one that waits for something to happen.
- In harness code and its unit tests, a bound or grace period, such as a deadline that fails a hung unit test.
- In harness code, polling a condition that has no signal. Build harness waits on `Env.await` in `wait.go`, or on `waitFor` and `defaultBackoff.until` where no `Env` exists.

## Conventions

- Run `make fmt` and `make lint` before committing.
- After a harness change, run `go test ./system_tests/v2/systest`, then again with `-race`. The run needs no build tag, but `TestReadWasmRoundTrips` needs the Stylus test programs from `make test-go-deps`.
- Scenarios must pass under every `TestRunner` flag set in `.github/workflows/_go-tests.yml`.
- Keep a helper unexported in the suite that uses it. Move it to `systest` when a second suite needs it or when it needs `Env` internals. A helper in `systest` follows the pitfalls below.
- Cover a config that reloads while the node runs with a unit test, not a scenario. Hand the component a config-fetcher closure, then change what it returns, as `broadcastclients_test.go` does.
- A new option lists its conflicts, panics, and non-obvious skips in its doc comment, where `go doc` shows them.
- `TestCIRunsEveryScenario` fails when a scenario, or one of its runs, skips in every CI job. Fix the skip or pin the axis explicitly. A test the reth step names must stay eligible for its external follower and reach only ArbOS versions that arb-reth supports.
- A scenario that schedules an ArbOS upgrade declares the version with `UpgradesArbOS`. Nothing checks the declaration, and a missing one fails the test's reth run.
- Before pinning `hash` or calling `h.Internals()`, read the README's [State scheme](README.md#state-scheme) and [Reaching a node's components](README.md#reaching-a-nodes-components).
- Add a changelog fragment, as the [root AGENTS.md](../../AGENTS.md#changelog-fragments) describes.

## Pitfalls

- Registration panics fail every test binary that imports the package. After changing options, run `go test -tags systest ./system_tests/v2/systest -run TestRunner -v -args -systest.dry-run`.
- A new `Env` or handle method calls `t.Helper()`, fails through `env` assertions, and guards with `requireL1` or `requireFollower`.
