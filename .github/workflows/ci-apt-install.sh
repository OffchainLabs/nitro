#!/usr/bin/env bash
#
# Runs `apt-get update` and installs the given packages, retrying an attempt
# whose update stalls with no error (NIT-6030) or that reaches a mirror
# mid-sync, which lists files it can't serve yet (NIT-6076).

set -euo pipefail

attempts=3
# A passing update, with a small install after it, finishes in under a minute.
timeout_secs=120
mirror_sync_errors='ubuntu\.com/ubuntu/\S+\s+404\s+Not Found|Mirror sync in progress\? \[IP:'
mirror_retry_secs=30

log=$(mktemp)
trap 'rm -f "$log"' EXIT

for attempt in $(seq 1 "$attempts"); do
    # A failed log write mustn't replace apt's status under pipefail.
    {
        sudo timeout --kill-after=10 "$timeout_secs" apt-get update &&
            sudo apt-get install -y --no-upgrade "$@"
    } 2>&1 | { tee "$log" || true; } && exit
    status=$?
    case $status in
        # timeout exits 124 after its TERM and 137 after its KILL.
        124 | 137)
            echo "::warning::apt-get update attempt $attempt of $attempts hung past ${timeout_secs}s"
            ;;
        *)
            # An apt error other than a syncing mirror would only repeat on a retry.
            grep -qE "$mirror_sync_errors" "$log" || exit "$status"
            echo "::warning::apt-get attempt $attempt of $attempts hit a mirror mid-sync"
            if [ "$attempt" -lt "$attempts" ]; then
                sleep "$mirror_retry_secs"
            fi
            ;;
    esac
done

echo "apt-get failed on all $attempts attempts" >&2
exit 1
