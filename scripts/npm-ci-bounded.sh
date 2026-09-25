#!/usr/bin/env bash
#
# Runs `npm <args> ci`, retrying an attempt that outlives its bound. npm
# sometimes never exits after a complete install (NIT-5772). A retry is safe
# because `npm ci` starts from a clean node_modules.

set -uo pipefail
# A process group per attempt lets the kill reach the scripts npm started.
set -m

attempts=${NPM_CI_ATTEMPTS:-3}
# CI installs finish in about 16s. A developer's cold install can take minutes
# and starts over from an empty node_modules on each attempt.
if [[ -n ${GITHUB_ACTIONS:-} ]]; then
    timeout_secs=${NPM_CI_TIMEOUT_SECS:-180}
else
    timeout_secs=${NPM_CI_TIMEOUT_SECS:-900}
fi

warn() {
    if [[ -n ${GITHUB_ACTIONS:-} ]]; then
        echo "::warning::$*" >&2
    else
        echo "warning: $*" >&2
    fi
}

# `kill -0` reports a zombie as alive. A finished child stays a zombie until
# `wait` reaps it.
proc_alive() {
    local state
    state=$(ps -o state= -p "$1" 2>/dev/null) || return 1
    [[ -n $state && $state != Z* ]]
}

for attempt in $(seq 1 "$attempts"); do
    npm "$@" ci &
    pid=$!

    deadline=$((SECONDS + timeout_secs))
    while proc_alive "$pid" && ((SECONDS < deadline)); do
        sleep 1
    done

    if ! proc_alive "$pid"; then
        wait "$pid"
        exit
    fi

    warn "npm ci attempt $attempt of $attempts hung after ${timeout_secs}s"
    kill -TERM -- "-$pid" 2>/dev/null
    for _ in {1..10}; do
        proc_alive "$pid" || break
        sleep 1
    done
    kill -KILL -- "-$pid" 2>/dev/null
    wait "$pid" 2>/dev/null
done

echo "npm ci hung on all $attempts attempts" >&2
exit 1
