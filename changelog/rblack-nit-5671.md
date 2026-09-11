### Internal
- Stop the external L1 test harness from serializing read-only RPCs behind its send-and-commit lock, and give the fork-transition tests' polling closures a scaled per-call deadline, so a stalled geth fails the test instead of hanging the package.
- Roll back the harness's L1 time offset when the commit that would have applied it fails, so a retrying caller no longer compounds the jump.
