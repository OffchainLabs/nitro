### Changed
- Narrowed the `meldataprovider` RPC transport to a `getProofData` stub on both the Go client and the Rust provider surface, ahead of the proof-data API replacing it

### Removed
- Removed the `nitromelconsumer` push namespace and its server; MEL message ingestion stays with the inbox reader and tracker
