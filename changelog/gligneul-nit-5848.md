### Added
- Added the `arb/sequencer/pga/rounds/blocksizefilled` metric.

### Changed
- The PGA boost of transactions left out of a block sealed for data size now shrinks with size.
- `arb/sequencer/pga/rounds/blockfilled` now counts only rounds ended by the block gas limit.

### Configuration
- Added `execution.sequencer.pga.size-penalty-exponent`.
