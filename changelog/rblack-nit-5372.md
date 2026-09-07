### Internal
- Unquarantine `TestRedisLockAny`: give the test lock a one-minute lease so a scheduling stall can no longer expire it mid-run and hand the lock to a second instance.
