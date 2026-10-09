#!/usr/bin/env bash
#
# Runs `apt-get update`, retrying an attempt that outlives its bound, then
# installs the given packages. `apt-get update` sometimes stalls with no
# error until the job's own cap cancels it (NIT-6030).

set -euo pipefail

attempts=3
# A passing update, with a small install after it, finishes in under a minute.
timeout_secs=120

for attempt in $(seq 1 "$attempts"); do
    sudo timeout --kill-after=10 "$timeout_secs" apt-get update && status=0 || status=$?
    case $status in
        0)
            sudo apt-get install -y --no-upgrade "$@"
            exit
            ;;
        # timeout exits 124 after its TERM and 137 after its KILL.
        124 | 137)
            echo "::warning::apt-get update attempt $attempt of $attempts hung past ${timeout_secs}s"
            ;;
        # Any other status is apt's own error. A retry would only repeat it.
        *) exit "$status" ;;
    esac
done

echo "apt-get update hung on all $attempts attempts" >&2
exit 1
