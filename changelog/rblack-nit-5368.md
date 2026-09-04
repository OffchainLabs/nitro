### Internal
- Unquarantine `TestBlocksReExecutorCommitState`: assert on-disk state with `rawdb.HasLegacyTrieNode` instead of `StateAt`, which also saw roots that RPC state finalizers had not released yet.
