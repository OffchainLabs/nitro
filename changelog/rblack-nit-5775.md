### Changed
- **Breaking:** `deploy` creates a BOLD rollup and supports only dev and test chains

### Configuration
- Added `deploy` flag `-stakeToken`, which defaults to a newly deployed WETH
- `deploy` flag `-loserEscrowAddress` defaults to the rollup owner
- `deploy` flag `-txtimeout` bounds the whole deployment
- **Breaking:** Removed `deploy` flag `-batchPosters`
- **Breaking:** Removed `deploy` flag `-batchPosterManger`
- **Breaking:** Removed `deploy` flag `-nativeTokenAddress`
- **Breaking:** Removed `deploy` flag `-maxDataSize`
- **Breaking:** Removed `deploy` flag `-authorizevalidators`
- **Breaking:** Removed `deploy` flag `-prod`
- **Breaking:** Removed `deploy` flag `-ownerAddress`, whose role the deploying account takes
