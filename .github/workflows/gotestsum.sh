#!/bin/bash

# $4="dashes-ok" allows a dash-prefixed value; without it, a leading dash means the value was omitted.
check_missing_value() {
    if [[ $1 -eq 0 || ( $2 == -* && ${4-} != dashes-ok ) ]]; then
        echo "missing $3 argument value"
        exit 1
    fi
}

timeout=""
tags=""
run=""
skip=""
packages="./..."
test_state_scheme=""
test_database_engine=""
test_redis=""
junitfile=""
log=true
race=false
cover=false
coverprofile=""
consensus_execution_in_same_process_use_rpc=false
test_mel=false
flaky=false
no_rerun=false
reduce_parallelism=false
systest_args=""
rerun_max_failures=30
while [[ $# -gt 0 ]]; do
  case $1 in
    --timeout)
      shift
      check_missing_value $# "$1" "--timeout"
      timeout=$1
      shift
      ;;
    --tags)
      shift
      check_missing_value $# "$1" "--tags"
      tags=$1
      shift
      ;;
    --run)
      shift
      check_missing_value $# "$1" "--run"
      run=$1
      shift
      ;;
    --skip)
      shift
      check_missing_value $# "$1" "--skip"
      skip=$1
      shift
      ;;
    --packages)
      shift
      check_missing_value $# "$1" "--packages"
      packages=$1
      shift
      ;;
    --test_state_scheme)
      shift
      check_missing_value $# "$1" "--test_state_scheme"
      test_state_scheme=$1
      shift
      ;;
    --test_database_engine)
      shift
      check_missing_value $# "$1" "--test_database_engine"
      test_database_engine=$1
      shift
      ;;
    --test_redis)
      shift
      check_missing_value $# "$1" "--test_redis"
      test_redis=$1
      shift
      ;;
    --race)
      race=true
      shift
      ;;
    --cover)
      cover=true
      shift
      ;;
    --coverprofile)
      shift
      check_missing_value $# "$1" "--coverprofile"
      coverprofile=$1
      shift
      ;;
    --consensus_execution_in_same_process_use_rpc)
     consensus_execution_in_same_process_use_rpc=true
      shift
      ;;
    --test_mel)
      test_mel=true
      shift
      ;;
    --nolog)
      log=false
      shift
      ;;
    --junitfile)
      shift
      check_missing_value $# "$1" "--junitfile"
      junitfile=$1
      shift
      ;;
    --flaky)
      flaky=true
      shift
      ;;
    --no-rerun)
      no_rerun=true
      shift
      ;;
    --reduce-parallelism)
      reduce_parallelism=true
      shift
      ;;
    --systest-args)
      shift
      check_missing_value $# "$1" "--systest-args" dashes-ok
      systest_args=$1
      shift
      ;;
    *)
      echo "Invalid argument: $1"
      exit 1
      ;;
  esac
done

if [ "$flaky" == true ]; then
  if [ "$run" != "" ]; then
    run="($run).*Flaky"
  else
    run="Flaky"
  fi
fi

# The command is assembled in pieces rather than one string because the retry
# below reruns the same leg with only the -run filter swapped, and it must not
# rebuild the tags, skip list and -args tail that define what the leg is.
gotestsum_flags="--format short-verbose --no-color=false"

if [ "$no_rerun" == true ]; then
  rerun_flags="--rerun-fails=0"
else
  rerun_flags="--rerun-fails=1 --rerun-fails-max-failures=$rerun_max_failures"
fi

# go test arguments that precede -run.
test_args_head=""

if [ "$timeout" != "" ]; then
  test_args_head="$test_args_head -timeout $timeout"
fi

if [ "$tags" != "" ]; then
  test_args_head="$test_args_head -tags=$tags"
fi

run_flag=""
if [ "$run" != "" ]; then
  run_flag="-run=\"$run\""
fi

# go test arguments that follow -run.
test_args_tail=""

if [ "$skip" != "" ] && [ "$flaky" == false ]; then
  test_args_tail="$test_args_tail -skip=\"$skip|Flaky\""
elif [ "$skip" != "" ]; then
  test_args_tail="$test_args_tail -skip=\"$skip\""
elif [ "$flaky" == false ]; then
  test_args_tail="$test_args_tail -skip=Flaky"
fi

if [ "$race" == true ]; then
  test_args_tail="$test_args_tail -race"
fi

if [ "$reduce_parallelism" == true ]; then
  jobs=${BUILD_JOBS:-$(nproc)}
  test_args_tail="$test_args_tail -p 1 -parallel $(( jobs > 4 ? jobs / 4 : 1 ))"
elif [ "$test_redis" != "" ]; then
  # Tests share a single external redis instance, so run packages serially.
  test_args_tail="$test_args_tail -p 1"
fi

# Held out of test_args_tail so the retry can drop it: the retry covers a handful
# of tests, so letting it write the profile would replace the leg's coverage with
# theirs. It has to precede -args, or go test never sees it and the test binary
# rejects it.
cover_flags=""
if [ "$cover" == true ]; then
  if [ "$coverprofile" == "" ]; then
    coverprofile="coverage.txt"
  fi
  printf -v escaped_coverprofile '%q' "$coverprofile"
  cover_flags="-coverprofile=$escaped_coverprofile -covermode=atomic -coverpkg=./...,./go-ethereum/..."
fi

# Everything from -args on is consumed by the test binary, so it stays last.
test_binary_args="-args"

if [ "$systest_args" != "" ]; then
    test_binary_args="$test_binary_args $systest_args"
fi

test_binary_args="$test_binary_args --"

if [ "$test_state_scheme" != "" ]; then
    test_binary_args="$test_binary_args --test_state_scheme=$test_state_scheme --test_loglevel=8"
else
    test_binary_args="$test_binary_args --test_loglevel=8" # Use error log level, which is the value 8 in the slog level enum for tests.
fi

if [ "$consensus_execution_in_same_process_use_rpc" == true ]; then
    test_binary_args="$test_binary_args --consensus_execution_in_same_process_use_rpc=true"
fi

if [ "$test_mel" == true ]; then
    test_binary_args="$test_binary_args --test_mel=true"
fi

if [ "$test_database_engine" != "" ]; then
    test_binary_args="$test_binary_args --test_database_engine=$test_database_engine"
fi

if [ "$test_redis" != "" ]; then
    test_binary_args="$test_binary_args --test_redis=$test_redis"
fi

if [ "$log" == true ]; then
    redirect="> >(stdbuf -oL tee -a full.log | grep -vE \"DEBUG|TRACE|INFO|seal\")"
else
    redirect="| grep -vE \"DEBUG|TRACE|INFO|seal\""
fi

# $1=packages $2=rerun flags $3=junit file $4=-run flag $5=coverage flags
build_cmd() {
  local c="stdbuf -oL gotestsum $gotestsum_flags --packages=\"$1\" $2"
  if [ "$3" != "" ]; then
    c="$c --junitfile \"$3\""
  fi
  printf '%s' "$c -- $test_args_head $4 $test_args_tail $5 $test_binary_args $redirect"
}

# GNU mktemp reads -t's argument as a template and rejects one without X's, so
# spell the template out rather than relying on the BSD prefix form.
tmp_dir=${TMPDIR:-/tmp}
stderr_log=$(mktemp "$tmp_dir/gotestsum-stderr.XXXXXX")
internal_junitfile=""
failure_list=""
stderr_shown=false

# cleanup removes the only copy of the captured stderr, so the flush belongs
# inside it. The flag keeps the normal path from printing the log twice.
show_stderr() {
  if [ "$stderr_shown" == false ]; then
    stderr_shown=true
    cat "$stderr_log" >&2
  fi
}

cleanup() {
  show_stderr
  rm -f "$stderr_log"
  if [ "$internal_junitfile" != "" ]; then
    rm -f "$internal_junitfile"
  fi
  if [ "$failure_list" != "" ]; then
    rm -f "$failure_list"
  fi
  return 0
}
trap cleanup EXIT

# Without a trap that exits, the script resumes past the interrupted line and
# reports the next line's status as its own.
trap 'exit 143' TERM
trap 'exit 130' INT

# The retry needs a JUnit report to know what failed, so make one even when the
# caller did not ask for a report of its own.
first_junitfile=$junitfile
if [ "$first_junitfile" == "" ]; then
  internal_junitfile=$(mktemp "$tmp_dir/gotestsum-junit.XXXXXX")
  first_junitfile=$internal_junitfile
fi

cmd=$(build_cmd "$packages" "$rerun_flags" "$first_junitfile" "$run_flag" "$cover_flags")

echo ""
echo "$cmd"

# Straight to a file, not through a process substitution: bash does not wait for
# one, and the panic-guard message is the last thing gotestsum writes before it
# exits, so the read below would race the tee that carries it.
eval "$cmd" 2>"$stderr_log"
status=$?
show_stderr

if [ "$status" -eq 0 ]; then
  exit 0
fi

# gotestsum sets its panic flag on any output line starting with "panic: ",
# including one a passing test printed, and then refuses to rerun anything in the
# invocation (NIT-5711). Rerun the recorded failures ourselves so a flake does not
# fail the leg. The tradeoff, when the guard fires on a genuine panic: tests that
# never started are absent from the report either way, but the leg can now go
# green with them unrun, where before it was always red.
if ! grep -q "rerun aborted because previous run had a suspected panic" "$stderr_log"; then
  exit 1
fi

# Written to a file first because bash does not report a process substitution's
# exit status, and the helper signals an unrerunnable report through it.
failure_list=$(mktemp "$tmp_dir/gotestsum-failures.XXXXXX")
python3 "$(dirname "${BASH_SOURCE[0]}")/junit_failures.py" "$first_junitfile" > "$failure_list"
list_status=$?

# A read loop rather than readarray, which macOS's bash 3.2 does not have.
failures=()
while IFS= read -r failure; do
  failures+=("$failure")
done < "$failure_list"

# Exit 3 means the report holds a failure with no test to rerun — a package that
# failed on its own, so passing the rest proves nothing about it.
if [ "$list_status" -eq 3 ]; then
  echo "not rerunning: the report has a package-level failure that no test rerun can clear"
  exit 1
fi

if [ "$list_status" -ne 0 ] || [ "${#failures[@]}" -eq 0 ] || [ "${#failures[@]}" -gt "$rerun_max_failures" ]; then
  echo "not rerunning: ${#failures[@]} recorded failures (max $rerun_max_failures)"
  exit 1
fi

retry_packages=""
retry_tests=""
for failure in "${failures[@]}"; do
  package=${failure%%$'\t'*}
  test_name=${failure##*$'\t'}
  case " $retry_packages " in *" $package "*) ;; *) retry_packages="$retry_packages $package";; esac
  case "|$retry_tests|" in *"|$test_name|"*) ;; *) retry_tests="$retry_tests|$test_name";; esac
done
retry_packages=${retry_packages# }
retry_tests=${retry_tests#|}

retry_junitfile=""
if [ "$junitfile" != "" ]; then
  # Named so the CI report step's junit*.xml glob still picks it up.
  retry_junitfile="${junitfile%.xml}-retry.xml"
fi

echo ""
echo "rerun aborted by gotestsum's panic guard; rerunning ${#failures[@]} recorded failure(s)"
cmd=$(build_cmd "$retry_packages" "--rerun-fails=0" "$retry_junitfile" "-run=\"^($retry_tests)\$\"" "")

echo "$cmd"

if ! eval "$cmd"; then
  exit 1
fi
