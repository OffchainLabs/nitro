### Internal

- Add Amsterdam fork selection, transition coverage, fee-escalation cases, withdrawal and blob-price coverage, and deterministic staker gas-drift tests.
- Run the standard, scheduled, MEL, and change-gated BOLD Go suites across an `l1-fork` matrix, against Amsterdam external geth in addition to the current preset.
- Log the selected L1 fork and selector environment when each system-test L1 starts.
- Pin one external geth per fork preset: the current lane runs the latest stable release, the amsterdam lane the devnet snapshot.
