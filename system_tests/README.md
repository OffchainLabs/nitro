# System tests

End-to-end tests that start real Nitro nodes. Most of them also start a real
go-ethereum (geth) process as the parent chain (the "external L1").

Write new system tests in v2, which has its own [README](v2/README.md). A test
goes here only when it needs a topology v2 can't build yet, such as an AnyTrust
committee or a BOLD challenge.

## Before the first run

```bash
make test-go-deps
```

This builds everything the tests need, including the pinned geth binary for
one L1 fork preset from `l1-forks.json`. It goes to
`target/bin/l1-<name>/geth` and is rebuilt only when that preset's pin
changes. To build just the geth binary:

```bash
make build-upstream-geth
```

`NITRO_TEST_L1_FORK` picks the preset to build, the same variable the tests
read, so switching preset means building its geth first:

```bash
NITRO_TEST_L1_FORK=osaka make build-upstream-geth
```

A preset whose `gethPin` names a branch rather than a release resolves to
whatever that branch points at when the binary is built. Make treats the
binary as up to date afterwards, so CI can be running a newer geth than you
are under the same pin. Delete the binary to pick the branch up again:

```bash
rm -f target/bin/l1-amsterdam/geth && make build-upstream-geth
```

## Running a test against a given L1 fork

Pick the fork preset with `NITRO_TEST_L1_FORK`. The value must be one of the
`name` fields in `l1-forks.json`. When it is unset or empty, the first entry
of the file is used.

```bash
NITRO_TEST_L1_FORK=osaka go test ./system_tests -run '^TestParentChainEthConfigForkTransition$' -count=1
```

That test moves the L1 across Osaka's BPO1 fork, so it skips under any other
preset, and a skip still prints `ok` and exits 0.

System tests v2 (`system_tests/v2`) honor `NITRO_TEST_L1_FORK` and
`NITRO_TEST_L1_GETH` the same way.

Each test that starts an external L1 logs which preset and binary it used:

```
l1-fork=amsterdam l1-geth=.../target/bin/l1-amsterdam/geth l1-geth-version=Geth/...
```

The harness dumps the chosen geth's built-in developer genesis and checks that
its list of scheduled forks matches `expectedDevForkSchedule` for the preset.
A mismatch means a geth pin was bumped and `l1-forks.json` needs updating. It
then applies the preset's `forkScheduleOverrides` (for example, removing a
placeholder fork or activating the fork under test at genesis). A test can
layer its own changes on top with `WithExternalL1GenesisOverrides`; the test
wins per key and a `nil` value deletes the key.

## Using your own geth binary

Set `NITRO_TEST_L1_GETH` to a path and the harness runs that binary instead of
the pinned one. `NITRO_TEST_L1_FORK` still selects the preset, so the expected
fork schedule and the genesis overrides come from the matching entry.

```bash
NITRO_TEST_L1_GETH=/path/to/geth NITRO_TEST_L1_FORK=osaka go test ./system_tests -run '^TestParentChainEthConfigForkTransition$' -count=1
```

## Where the code lives

- `util/testhelpers/externall1`: starts and drives the geth process, reads
  `l1-forks.json`. System tests v2 use it too.
- `external_l1.go`: `CreateExternalL1`, which adds v1's test accounts and
  funding on top.
- `common_test.go`: `NodeBuilder`, which calls into the above when a test asks
  for an external L1 with `DefaultConfig(t, true)`.
- `l1-forks.json` (repo root): the ordered list of presets, shared with the
  Makefile and CI.
