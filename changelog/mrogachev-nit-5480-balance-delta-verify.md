### Fixed
- Block executor verifies the observed balance delta against `BalanceLedger` at block end: minted funds fail the block, burnt funds are logged (or fail in debug mode).
