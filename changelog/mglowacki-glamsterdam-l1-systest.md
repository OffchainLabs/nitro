### Internal

- Add Amsterdam fork selection, transition coverage, fee-escalation cases, withdrawal and blob-price coverage, and deterministic staker gas-drift tests.
- Run the standard, scheduled, MEL, and change-gated BOLD Go suites across an `l1-fork` matrix, against Amsterdam external geth in addition to the osaka preset.
- Log the selected L1 fork and selector environment when each system-test L1 starts.
- Pin one external geth per fork preset: the osaka lane runs the latest stable release, the amsterdam lane the devnet snapshot.
- Make the `l1-fork` input required in every reusable workflow, so a caller that omits it fails at parse time instead of silently running the default fork.
- Centralize the tested external L1 forks, their geth pins, and expected dev-genesis fork schedules in `l1-forks.json`, read by the CI fork matrices, the Makefile, the nightly pin-freshness check, and the system-test harness.
- Build the pinned external geth binaries as part of `make test-go-deps`, so the documented system-test prerequisite covers everything the tests need. They are file targets now, rebuilt only when a pin moves in `l1-forks.json`.
