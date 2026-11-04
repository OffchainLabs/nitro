### Fixed
- Hanging up a submission no longer withdraws the tx; it stays queued until sequenced or expired
- Same-nonce rejection now lasts as long as the tx is queued, not as long as its RPC call
### Added
- `arb/sequencer/transactions/dropped/clienttimeout/counter`: txs dropped at the client's timeout
### Changed
- `arb/sequencer/transactions/dropped/queuetimeout` no longer counts drops at the client's timeout
