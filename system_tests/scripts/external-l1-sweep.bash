#!/usr/bin/env bash
# Sweep system tests one-by-one against a selected external L1 fork and record
# per-test results.
#
# Each test runs in its own process with its own timeout, so a hang or panic
# in one test cannot abort the sweep. The run is resumable: tests already
# present in results.tsv are skipped on re-invocation. Failures are re-run
# once with the selectors unset, i.e. on the default current-preset external
# L1, to separate selected-fork breakage from tests that fail on both presets.
#
# Results land in <outdir>:
#   results.tsv   name<TAB>status   status: pass|fail
#   baseline.tsv  name<TAB>status   default-preset rerun of the failures
#   summary.tsv   name<TAB>verdict<TAB>signature
#   logs/<test>.log, baseline-logs/<test>.log
set -u -o pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

JOBS=4
TIMEOUT=10m
OUTDIR=""
GETH="$ROOT/target/bin/geth"
FORK=amsterdam
RUN_REGEX='^Test'
TAGS=""
FLAKY_ONLY=""

usage() {
    echo "usage: $0 [-j jobs] [-t per-test-timeout] [-o outdir] [-g geth-binary] [-f current|amsterdam] [-r test-name-regex] [-T build-tags] [-F]" >&2
    echo "  -F  sweep ONLY Flaky-suffixed tests (default excludes them, mirroring CI)" >&2
    exit 1
}

while getopts "j:t:o:g:f:r:T:Fh" opt; do
    case "$opt" in
    j) JOBS="$OPTARG" ;;
    t) TIMEOUT="$OPTARG" ;;
    o) OUTDIR="$OPTARG" ;;
    g) GETH="$OPTARG" ;;
    f) FORK="$OPTARG" ;;
    r) RUN_REGEX="$OPTARG" ;;
    T) TAGS="$OPTARG" ;;
    F) FLAKY_ONLY=1 ;;
    *) usage ;;
    esac
done

if [ -z "$OUTDIR" ]; then
    # Per-lane default so tagged/Flaky sweeps don't clobber the main lane's results.
    OUTDIR="$ROOT/target/external-l1-sweep${TAGS:+-${TAGS//,/-}}${FLAKY_ONLY:+-flaky}"
fi

if [ ! -x "$GETH" ]; then
    echo "geth binary not found at $GETH (build it with 'make build-upstream-geth')" >&2
    exit 1
fi

# The script cds around; keep user-supplied paths usable from anywhere.
mkdir -p "$OUTDIR"
OUTDIR="$(cd "$OUTDIR" && pwd)"
GETH="$(cd "$(dirname "$GETH")" && pwd)/$(basename "$GETH")"

TESTBIN="$OUTDIR/systests.test"
TSV="$OUTDIR/results.tsv"
BASELINE_TSV="$OUTDIR/baseline.tsv"
SUMMARY_TSV="$OUTDIR/summary.tsv"
mkdir -p "$OUTDIR/logs" "$OUTDIR/baseline-logs"
touch "$TSV"

echo "Building test binary${TAGS:+ (tags: $TAGS)}..."
(cd "$ROOT" && go test -c ${TAGS:+-tags "$TAGS"} -o "$TESTBIN" ./system_tests) || exit 1

# Main-lane scope: default build tags, Flaky-suffixed tests excluded
# (mirrors CI's -skip=Flaky). With -F, sweep only the Flaky tests instead.
all_tests="$OUTDIR/all_tests.txt"
if [ -n "$FLAKY_ONLY" ]; then
    flaky_filter=(grep 'Flaky$')
else
    flaky_filter=(grep -v 'Flaky$')
fi
(cd "$ROOT/system_tests" && "$TESTBIN" -test.list "$RUN_REGEX") | "${flaky_filter[@]}" | sort >"$all_tests"

# Resume: drop tests that already have a result.
todo="$OUTDIR/todo.txt"
cut -f1 "$TSV" | sort -u >"$OUTDIR/done.txt"
comm -23 "$all_tests" "$OUTDIR/done.txt" >"$todo"
total_all=$(wc -l <"$all_tests" | tr -d ' ')
total_todo=$(wc -l <"$todo" | tr -d ' ')
echo "$total_all tests in scope, $total_todo left to run (jobs=$JOBS, timeout=$TIMEOUT)"

run_one() {
    local name="$1" mode="$2" logdir tsv
    if [ "$mode" = external ]; then
        logdir="$OUTDIR/logs" tsv="$TSV"
    else
        logdir="$OUTDIR/baseline-logs" tsv="$BASELINE_TSV"
    fi
    # The baseline keeps the same binary and only drops back to the current
    # preset, so a failure difference isolates the selected fork.
    local gethenv="$GETH" forkenv=current
    if [ "$mode" = external ]; then
        forkenv="$FORK"
    fi
    local status=fail
    # </dev/null: the workers iterate a file on stdin; without this the test
    # process inherits and consumes it, silently skipping tests.
    if (cd "$ROOT/system_tests" &&
        NITRO_TEST_L1_FORK="$forkenv" \
            NITRO_TEST_L1_GETH="$gethenv" \
            "$TESTBIN" -test.run "^${name}\$" -test.count=1 -test.timeout "$TIMEOUT" -test.v) \
        >"$logdir/$name.log" 2>&1 </dev/null; then
        # A test that skips itself still exits 0 — don't count it as a pass.
        if grep -q '^--- SKIP' "$logdir/$name.log"; then
            status=skip
        else
            status=pass
        fi
    fi
    printf '%s\t%s\n' "$name" "$status" >>"$tsv"
    echo "[$mode/$status] $name"
}

# Round-robin the todo list over $JOBS sequential background workers.
worker() {
    local idx="$1" i=0
    while IFS= read -r name; do
        if [ $((i % JOBS)) -eq "$idx" ]; then
            run_one "$name" external
        fi
        i=$((i + 1))
    done <"$todo"
}

for w in $(seq 0 $((JOBS - 1))); do
    worker "$w" &
done
wait

# Baseline phase: rerun every failure on the default current-preset external L1.
: >"$BASELINE_TSV"
failures="$OUTDIR/failures.txt"
awk -F'\t' '$2=="fail"{print $1}' "$TSV" | sort -u >"$failures"
echo "$(wc -l <"$failures" | tr -d ' ') failures; re-running on the default preset for baseline..."
while IFS= read -r name; do
    run_one "$name" baseline
done <"$failures"

# Summary: classify selected-fork-only failures by log signature.
signature() {
    local log="$1"
    if grep -q 'nil pointer dereference' "$log"; then
        echo nil-pointer
    elif grep -Eq 'intrinsic gas too low|out of gas|insufficient gas|gas limit reached' "$log"; then
        echo gas
    elif grep -Eq 'blobs? not found|blob .* not found' "$log"; then
        echo blob
    elif grep -Eq 'panic: test timed out' "$log"; then
        echo timeout
    elif grep -Eq 'hash mismatch|header not found' "$log"; then
        echo header
    elif grep -Eq 'max fee|fee cap|underpriced|nonce too low' "$log"; then
        echo fees
    else
        echo unknown
    fi
}

: >"$SUMMARY_TSV"
while IFS= read -r name; do
    baseline_status=$(awk -F'\t' -v n="$name" '$1==n{print $2}' "$BASELINE_TSV")
    if [ "$baseline_status" = pass ]; then
        verdict=selected-fork-only
    else
        verdict=fails-on-current-preset-too
    fi
    printf '%s\t%s\t%s\n' "$name" "$verdict" "$(signature "$OUTDIR/logs/$name.log")" >>"$SUMMARY_TSV"
done <"$failures"

echo
echo "=== Sweep complete ==="
echo "pass: $(awk -F'\t' '$2=="pass"' "$TSV" | wc -l | tr -d ' ')  skip: $(awk -F'\t' '$2=="skip"' "$TSV" | wc -l | tr -d ' ')  fail: $(wc -l <"$failures" | tr -d ' ') (of $total_all)"
if [ -s "$SUMMARY_TSV" ]; then
    echo "Failure verdicts (see $SUMMARY_TSV):"
    cut -f2 "$SUMMARY_TSV" | sort | uniq -c
    echo "Selected-fork-only failures by signature:"
    awk -F'\t' '$2=="selected-fork-only"{print $3}' "$SUMMARY_TSV" | sort | uniq -c
fi
