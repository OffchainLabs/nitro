# System tests

End-to-end tests that start real Nitro nodes. Most of them also start a real
go-ethereum (geth) process as the parent chain (the "external L1").

## Before the first run

```bash
make test-go-deps
```

This builds everything the tests need, including one pinned geth binary per
L1 fork preset listed in `l1-forks.json`. The binaries land in
`target/bin/l1-<name>/geth` and are rebuilt only when a pin in that file
changes. To build just the geth binaries:

```bash
make build-upstream-geth
```

## Running a test against a given L1 fork

Pick the fork preset with `NITRO_TEST_L1_FORK`. The value must be one of the
`name` fields in `l1-forks.json`. When it is unset or empty, the first entry
of the file is used.

```bash
NITRO_TEST_L1_FORK=amsterdam go test ./system_tests -run '^TestExternalL1AmsterdamTransition$' -count=1
```

That test asserts on Amsterdam-only header fields, so it skips under any other
preset, and a skip still prints `ok` and exits 0.

System tests v2 (`system_tests/v2`) has no equivalent yet: its `WithL1()` helper
builds an in-process L1 and does not honor `NITRO_TEST_L1_FORK`, so there is
currently no way to run a v2 scenario against a specific L1 fork preset.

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
NITRO_TEST_L1_GETH=/path/to/geth NITRO_TEST_L1_FORK=amsterdam go test ./system_tests -run '^TestExternalL1AmsterdamTransition$' -count=1
```

## Where the code lives

- `external_l1.go`: starts and drives the geth process, reads `l1-forks.json`.
- `common_test.go`: `NodeBuilder`, which calls into the above when a test asks
  for an external L1 with `DefaultConfig(t, true)`.
- `l1-forks.json` (repo root): the ordered list of presets, shared with the
  Makefile and CI.
