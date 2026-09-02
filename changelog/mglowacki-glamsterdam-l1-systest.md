### Internal

- Add Amsterdam fork selection, transition coverage, fee-escalation cases, and withdrawal coverage.
- Run the standard, scheduled, MEL, and change-gated BOLD Go suites across an `l1-fork` matrix, against Amsterdam external geth in addition to the osaka preset.
- Log the selected L1 fork and selector environment when each system-test L1 starts.
- Pin one external geth per fork preset: the osaka lane runs the latest stable release, the amsterdam lane the devnet snapshot.
- Make the `l1-fork` input required in every reusable workflow, so a caller that omits it fails at parse time instead of silently running the default fork.
- Centralize the tested external L1 fork presets in `l1-forks.json`, an ordered list of entries each carrying the geth pin, the expected dev-genesis fork schedule and typed fork-time overrides, read by the CI fork matrices, the Makefile, the nightly pin-freshness check, and the system-test harness. The first entry is the default preset for an empty `NITRO_TEST_L1_FORK` and the pin-freshness check. Test genesis overrides layer on the preset's overrides instead of replacing them.
- Run the nightly execution-spec-tests as a standalone job outside the `l1-fork` matrix: it tests a dockerized nitro-devnode with no L1, so it runs once instead of once per fork.
- Build the pinned external geth binaries as part of `make test-go-deps`, so the documented system-test prerequisite covers everything the tests need. They are file targets now, rebuilt only when a pin moves in `l1-forks.json`.
