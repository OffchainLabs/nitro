### Internal
- Unquarantine `TestRedisBatchPosterHandoff`: stop shortening the batch poster's redis lease to 100 ms, so a slow post on a loaded runner can no longer expire it before the rival poster's attempt.
