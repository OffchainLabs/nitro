### Configuration
- `sequencer.queue-size` default raised from 1024 to 100000 and must be positive.
### Changed
- The sequencer rejects new transactions immediately when its tx queue is full instead of waiting for the queue timeout.
- Added metric `arb/sequencer/transactions/rejected/queuefull/counter`.
