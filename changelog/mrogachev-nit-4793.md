### Configuration
- Add `pruning.enable` to `transaction-filterer`.
- Add `pruning.parent-chain.connection` to `transaction-filterer`.
- Add `pruning.parent-chain.bridge` to `transaction-filterer`.
- Add `pruning.start-delayed-msg-idx` to `transaction-filterer`.
- Add `pruning.start-parent-block` to `transaction-filterer`.
- Add `pruning.poll-interval` to `transaction-filterer`.
- Add `pruning.parent-block-chunk-size` to `transaction-filterer`.

### Internal
- `transaction-filterer` prunes on-chain filter entries once their delayed messages are sequenced.
