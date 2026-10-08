### Fixed
- nitro-reth: charge rejected txs TX_GAS against the block compute budget, matching Go.
- nitro-reth: skip scheduled retries whose ticket was deleted earlier in the block, like Go.
- nitro-reth: keep processing txs after one exceeds the block gas limit, like Go.
