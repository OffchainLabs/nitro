### Internal
- Unquarantine `TestRedisBatchPosterHandoff`: give the batch poster's redis lock a one-minute lease so a slow post on a loaded runner can no longer expire it before the rival poster's attempt.
