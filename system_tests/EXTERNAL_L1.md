# Running system tests against an external L1

Root system tests that create an L1 launch `target/bin/geth` as the parent
chain. There is no in-process L1 fallback. Build the default binary with
`make build-upstream-geth`; a missing or invalid binary reports that command.
`NITRO_TEST_L1_GETH` is an optional override, and a configured but invalid
override fails instead of falling back to the default. Tests that do not create
an L1 never resolve the path. The independent `system_tests/v2` harness keeps
its own simulated L1.

`NITRO_TEST_L1_FORK` selects the fork preset the external geth runs:

| `NITRO_TEST_L1_FORK` | Result |
| --- | --- |
| unset | Current preset |
| `current` | Current preset |
| `amsterdam` | Amsterdam preset |
| any other value | Fails with an unknown-fork error |

The current preset removes `bogotaTime` from geth's developer genesis, leaving
Osaka as the latest scheduled fork and matching Nitro's current test
configuration. The Amsterdam preset uses `--override.amsterdam 0` during
genesis initialization and node startup.

Each L1 instance logs one line when it starts: the fork preset it enforces
(same names as CI's `l1-fork` matrix), the binary it launched, and that
binary's self-reported version — the binary drifts because it is installed
from a moving branch:

```text
l1-fork=amsterdam l1-geth=/path/to/repo/target/bin/geth l1-geth-version=Geth/v1.17.6-unstable/darwin-arm64/go1.26.5
```

Use verbose test output and grep for `l1-fork=` to inspect it:

```sh
go test ./system_tests -run '^TestBlockHash$' -v 2>&1 | grep 'l1-fork='
```

## Local commands

The Makefile installs the configured upstream geth into `target/bin/geth`.
The default source is the moving `glamsterdam-devnet-8` branch, selected only
as the implementation that can run both presets. Beyond that one target the
interface is plain `go test` plus the selector environment variables:

```sh
make build-upstream-geth
go test ./system_tests -run '^TestBlockHash$'
NITRO_TEST_L1_FORK=amsterdam go test ./system_tests -run '^TestBlockHash$'
NITRO_TEST_L1_FORK=amsterdam go test -tags challengetest ./system_tests -run TestChallenge -skip Flaky
```

`NITRO_TEST_L1_GETH=/path/to/geth` overrides the binary.

## Amsterdam behavior

Amsterdam value transfers consume exactly:

- 21,000 gas when the recipient already exists.
- 204,600 gas when the transfer creates the recipient: the 21,000 intrinsic
  cost plus 120 state bytes at 1,530 gas per byte.

`BlockchainTestInfo.NewAccountTransferGas` carries the selected fork's exact
creation cost. `TestClient.FundNewAccount` sets that exact limit and checks the
receipt from both directions. The external harness also verifies Amsterdam's
`blockAccessListHash` and `slotNumber` RPC fields and checks that the typed
header reproduces the RPC hash. The current preset performs the hash check only.

The batch-poster EIP-7623 inference is unreliable on Amsterdam parent chains.
Amsterdam test configuration therefore declares `parent-chain-eip7623=yes`
when the setting remains `auto`; production `auto` behavior is unchanged and
logs a warning asking operators to declare `yes`/`no` or force blobs with
`ignore-blob-price`.

## Transition hook

A non-nil `WithExternalL1GenesisOverrides` map owns the external genesis fork
schedule and suppresses the automatic per-preset genesis changes.
`TestExternalL1AmsterdamTransition` uses it to start before Amsterdam and then
cross `amsterdamTime` with `AdvanceL1Time`. `TestParentChainEthConfigForkTransitionFlaky`
uses it on the current preset to start in Osaka and cross `bpo1Time`; it skips
on any other fork, retains its `Flaky` suffix, and so stays excluded by the
standard `-skip Flaky` invocations. Because a caller-owned schedule may place
Amsterdam in the future, it keeps the current fork's transfer-gas baseline.

## Harness emulation

- Transactions are accepted over IPC and synchronously sealed with
  `testing_commitBlockV1`. Batched submissions can be forced into one block.
- Blob sidecars are indexed by versioned hash and served through a local
  `BlobReader`.
- `safe` maps to `latest`; `finalized` maps to the latest 32-block boundary.
- Reorg helpers use the engine API, retaining abandoned blocks.
- `HoldMining` and `ReleaseMining` expose controlled pool timing for fee
  escalation and staker estimate-to-execution drift tests. Release preserves
  submission order while collapsing replacements by sender and nonce.

Amsterdam-only tests resolve the effective fork and skip on the current preset.

## Amsterdam coverage

The focused coverage includes:

- fork activation under a running Nitro node;
- exact new-account and existing-account transfer gas;
- multiple blob transactions in one parent-chain block;
- blob/calldata price comparison with the EIP-7623 rule declared explicitly;
- dataposter replace-by-fee while mining is held;
- ordinary-confirmation withdrawals and L1 calldata execution via the outbox;
- deterministic staker gas-drift measurements around held batches.

The Go CI workflows build `target/bin/geth` and use it through the default
path. Their `l1-fork` matrix runs both presets.
