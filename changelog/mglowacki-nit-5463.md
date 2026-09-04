### Fixed
- Fix the sequencer feed backlog panicking with `makeslice: len out of range`, or returning a spurious "message not found" error, when a client reads the backlog while messages are appended or confirmed.

### Internal
- Fix and re-enable the flaky `TestBacklogRaceCondition` test.
