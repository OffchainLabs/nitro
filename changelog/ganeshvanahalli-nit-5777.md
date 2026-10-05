### Internal
- Record the sequencer batch and delayed message preimages a MEL0 replay needs to walk the Bridge's accumulators, with the layouts they commit to centralized in `arbnode/mel`
- `staker.InboxTrackerInterface` gains `GetDelayedCount`, so a requested delayed message is bounds-checked the way batches already are
