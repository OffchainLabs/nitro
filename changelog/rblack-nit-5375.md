### Internal
- Unquarantine `TestParentChainEthConfigForkTransition`: assert `MaxBlobGasPerBlock` against the observed post-BPO1 header instead of the header reader's latest header, which can still predate the fork when the `eth_config` poller has already moved on.
