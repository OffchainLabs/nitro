### Added
- Forwarders can pass eth_sendRawTransactionSync to the sequencer instead of waiting locally

### Configuration
- Add `execution.forwarder.forward-sync-calls` (default false) to enable that routing
- Add `execution.sequencer.forwarder.forward-sync-calls` (default false) for inactive sequencers
