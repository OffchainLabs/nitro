### Internal
- Allow running an external execution client (arbitrum-reth) as the follower node in v2 system tests: `-systest.follower-exec=<path to arb-reth>` upgrades eligible tests to a multi-node topology whose follower is a shared spawned arb-reth driven over the execution RPC, and checks per-block hash parity against the geth sequencer.
