#!/usr/bin/env bash
# Smoke tests for the paths .github/workflows/gotestsum.sh takes only after a failure:
# its own retry and the report and profile it leaves, its refusal to retry a panic,
# and a kill of the script alone.
# Builds throwaway Go modules; needs go, gotestsum, python3, and stdbuf, but no network.
set -euo pipefail

script_dir=$(cd "$(dirname "$0")" && pwd)
wrapper="$script_dir/../.github/workflows/gotestsum.sh"

tmp=$(mktemp -d)
pid=""
release=""

# The release file lets a held test finish, so the killed wrapper exits before $tmp is removed.
cleanup() {
  if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
    touch "$release" 2>/dev/null || true
    kill -TERM "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  fi
  rm -rf "$tmp"
}
trap cleanup EXIT

failures=0

pass() {
  echo "PASS: $1"
}

fail() {
  echo "FAIL: $1: $2" >&2
  failures=$((failures + 1))
}

# Creates a module at $1 with one package per remaining "name:source" argument.
make_module() {
  local dir="$1" spec pkg
  shift
  mkdir -p "$dir/tmp"
  printf 'module smoke\n\ngo 1.21\n' > "$dir/go.mod"
  for spec in "$@"; do
    pkg=${spec%%:*}
    mkdir -p "$dir/$pkg"
    printf 'package %s\n\n%s\n' "$pkg" "${spec#*:}" > "$dir/$pkg/${pkg}_test.go"
  done
}

temp_files_left() {
  [ -n "$(find "$1/tmp" -name 'gotestsum-*' -print -quit)" ]
}

# Reports the exit code through $status, because set -e would end the script on it.
run_wrapper() {
  local dir="$1"
  shift
  status=0
  (cd "$dir" && TMPDIR="$dir/tmp" bash "$wrapper" --packages ./... "$@" >"$dir/stdout" 2>"$dir/stderr") || status=$?
}

loud_pass='import (
	"fmt"
	"testing"
)

func TestLoud(t *testing.T) { fmt.Println("panic: printed by a passing test") }'

fail_once='import (
	"os"
	"path/filepath"
	"testing"
)

func TestFailsOnce(t *testing.T) {
	marker := filepath.Join(os.Getenv("SMOKE_STATE"), "attempted")
	if _, err := os.Stat(marker); err != nil {
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Fatal("first attempt fails")
	}
}'

# Passes on a retry, so only the script's refusal to retry a panic keeps the leg red.
panic_once='import (
	"os"
	"path/filepath"
	"testing"
)

func TestPanicsOnce(t *testing.T) {
	marker := filepath.Join(os.Getenv("SMOKE_STATE"), "attempted")
	if _, err := os.Stat(marker); err != nil {
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		panic("a real panic")
	}
}'

# Holds the test open until the harness has sent its signal.
wait_for_release='import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHeld(t *testing.T) {
	state := os.Getenv("SMOKE_STATE")
	fmt.Println("panic: printed so gotestsum writes to stderr")
	if err := os.WriteFile(filepath.Join(state, "started"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(state, "release")); err == nil {
			break
		}
	}
	t.Fatal("fail so gotestsum reports on stderr")
}'

name="retry clears a failure after a passing test printed a panic line"
dir="$tmp/retry"
make_module "$dir" "loud:$loud_pass" "shaky:$fail_once"
# Gives the coverage profile a block that only the first run, never the retry, executes.
printf 'package loud\n\nvar loaded bool\n\nfunc init() { loaded = true }\n' > "$dir/loud/loud.go"
SMOKE_STATE="$dir/tmp" run_wrapper "$dir" --junitfile "$dir/junit.xml" --cover --coverprofile "$dir/cover.txt"
if [ "$status" -ne 0 ]; then
  fail "$name" "exit $status, want 0"
elif ! grep -q "rerunning 1 recorded failure(s)" "$dir/stdout"; then
  fail "$name" "exit 0 without the script's own retry"
elif temp_files_left "$dir"; then
  fail "$name" "temp files left in TMPDIR"
else
  pass "$name"
fi

name="the leg's JUnit report keeps the failure the retry cleared"
if ! grep -qs "<failure" "$dir/junit.xml"; then
  fail "$name" "junit.xml has no failure"
elif [ ! -f "$dir/junit-retry.xml" ] || grep -qs "<failure" "$dir/junit-retry.xml"; then
  fail "$name" "junit-retry.xml is missing or records a failure"
else
  pass "$name"
fi

name="the retry leaves the leg's coverage profile intact"
if ! grep -Eqs '^smoke/loud/loud\.go:.* [1-9][0-9]*$' "$dir/cover.txt"; then
  fail "$name" "cover.txt has no executed block from the loud package"
else
  pass "$name"
fi

name="a real panic keeps the leg red"
dir="$tmp/panic"
make_module "$dir" "boom:$panic_once"
SMOKE_STATE="$dir/tmp" run_wrapper "$dir"
if [ "$status" -ne 1 ]; then
  fail "$name" "exit $status, want 1"
elif ! grep -q "not rerunning: the report holds a failure no test rerun can clear" "$dir/stdout"; then
  fail "$name" "exit 1 without the script refusing the retry"
elif temp_files_left "$dir"; then
  fail "$name" "temp files left in TMPDIR"
else
  pass "$name"
fi

name="killing the script alone keeps its stderr and its disk"
dir="$tmp/killed"
make_module "$dir" "held:$wait_for_release"
release="$dir/tmp/release"
# The cap turns a regression into a fast SIGXFSZ on macOS instead of a full disk.
(
  ulimit -f 10240
  cd "$dir"
  SMOKE_STATE="$dir/tmp" TMPDIR="$dir/tmp" exec bash "$wrapper" --packages ./... >"$dir/stdout" 2>"$dir/stderr"
) &
pid=$!
# A cold runner compiles the standard library before the held test can start.
for _ in $(seq 1800); do
  if [ -e "$dir/tmp/started" ] || ! kill -0 "$pid" 2>/dev/null; then
    break
  fi
  sleep 0.1
done
started=false
if [ -e "$dir/tmp/started" ]; then
  started=true
  kill -TERM "$pid" 2>/dev/null || true
fi
touch "$release"
status=0
wait "$pid" || status=$?
pid=""
if [ "$started" = false ]; then
  fail "$name" "the held test never started (wrapper exit $status): $(tail -n 3 "$dir/stderr")"
elif [ "$status" -ne 143 ]; then
  fail "$name" "exit $status, want 143"
elif ! grep -q "rerun aborted because previous run had a suspected panic" "$dir/stderr"; then
  fail "$name" "gotestsum's stderr never reached the caller"
elif temp_files_left "$dir"; then
  fail "$name" "temp files left in TMPDIR"
else
  pass "$name"
fi

if [ "$failures" -ne 0 ]; then
  echo "$failures test(s) failed" >&2
  exit 1
fi
