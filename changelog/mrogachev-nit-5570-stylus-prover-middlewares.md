### Changed
- arb-reth now instruments Stylus programs with the prover's middlewares instead of its own copy

### Fixed
- Fixed-memory Stylus programs no longer call `pay_for_memory_grow` on `memory.grow` in arb-reth
