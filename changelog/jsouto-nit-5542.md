### Internal
- Add PGA system tests for transaction handling and orderer configuration: gather-time filters, nonce-gap cache revival and expiry, invalid-tx discard, calldata push-back block pacing, the collect-tips toggle, force-FIFO, and the pre-ArbOS-60 gate.
- Add Sequencer.TakeBlockThrottlesForTesting so tests can assert the block pacing without timing block arrivals.
