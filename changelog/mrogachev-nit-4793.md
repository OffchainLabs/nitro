### Configuration
- Add `pruning.enable` to `transaction-filterer`.
- Add `pruning.parent-chain.connection` to `transaction-filterer`.
- Add `pruning.parent-chain.bridge` to `transaction-filterer`.
- Add `pruning.child-chain.connection` to `transaction-filterer`.
- Add `pruning.start-parent-block` to `transaction-filterer`.
- Add `pruning.poll-interval` to `transaction-filterer`.
- Add `pruning.parent-block-chunk-size` to `transaction-filterer`.

### Added
- Add `arb/tx_filterer/delete_success_total` metric.
- Add `arb/tx_filterer/delete_failure_total` metric.
- Add `arb/tx_filterer/unfilter_queue_depth` metric.

### Internal
- `transaction-filterer` prunes on-chain filter entries once their delayed messages are sequenced.
- `transaction-filterer` retries sequencer RPC calls matching `sequencer.retry-errors`.
