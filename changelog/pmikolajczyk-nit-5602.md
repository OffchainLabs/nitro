### Internal
- `StylusEvmApi` adopts arbutil's `StorageCache`: the storage-cache slot cap (`EvmData.storage_cache_limit`, 0 on-chain per Go) is wired end to end with its distinct outcome (Go status byte 6), and partial out-of-gas flushes now write a deterministic, key-sorted prefix of the dirty slots
