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

# Node 24 can hang in process.exit() when a V8 background task waits for a
# GC (nodejs/node#64274). V8 starts no such task under --single-threaded,
# which NODE_OPTIONS rejects.
npm_cli=$(readlink -f "$(command -v npm)" 2>/dev/null)
if [[ $npm_cli == *.js ]]; then
    npm=(node --single-threaded "$npm_cli")
else
    npm=(npm)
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

# A hung npm's main thread sits in a futex wait. The other threads' state and
# kernel stacks are what show what it waits on.
dump_threads() {
    local pid task
    [[ -d /proc/$1 ]] || return 0
    [[ -n ${GITHUB_ACTIONS:-} ]] && echo "::group::Threads of the hung npm ci"
    for pid in $(pgrep -g "$1"); do
        echo "### pid $pid: $(tr '\0' ' ' <"/proc/$pid/cmdline")"
        for task in /proc/"$pid"/task/*; do
            echo "thread ${task##*/} $(cat "$task/comm"): $(sed 's/.*) //' "$task/stat" | cut -d' ' -f1) $(cat "$task/wchan")"
            sudo -n cat "$task/stack" 2>/dev/null
        done
        ls -l "/proc/$pid/fd"
    done
    [[ -n ${GITHUB_ACTIONS:-} ]] && echo "::endgroup::"
}

for attempt in $(seq 1 "$attempts"); do
    "${npm[@]}" "$@" ci &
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
    dump_threads "$pid" >&2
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
