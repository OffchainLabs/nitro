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

# Add the gotestsum flags first
cmd="stdbuf -oL gotestsum --format short-verbose --packages=\"$packages\""

if [ "$no_rerun" == true ]; then
  cmd="$cmd --rerun-fails=0"
else
  cmd="$cmd --rerun-fails=1 --rerun-fails-max-failures=30"
fi

cmd="$cmd --no-color=false"

if [ "$junitfile" != "" ]; then
  cmd="$cmd --junitfile \"$junitfile\""
fi

# Append the separator and go test arguments
cmd="$cmd --"

if [ "$timeout" != "" ]; then
  cmd="$cmd -timeout $timeout"
fi

if [ "$tags" != "" ]; then
  cmd="$cmd -tags=$tags"
fi

if [ "$run" != "" ]; then
  cmd="$cmd -run=\"$run\""
fi

if [ "$skip" != "" ] && [ "$flaky" == false ]; then
  cmd="$cmd -skip=\"$skip|Flaky\""
elif [ "$skip" != "" ]; then
  cmd="$cmd -skip=\"$skip\""
elif [ "$flaky" == false ]; then
  cmd="$cmd -skip=Flaky"
fi

if [ "$race" == true ]; then
  cmd="$cmd -race"
fi

if [ "$cover" == true ]; then
  if [ "$coverprofile" == "" ]; then
    coverprofile="coverage.txt"
  fi
  printf -v escaped_coverprofile '%q' "$coverprofile"
  cmd="$cmd -coverprofile=$escaped_coverprofile -covermode=atomic -coverpkg=./...,./go-ethereum/..."
fi

if [ "$reduce_parallelism" == true ]; then
  jobs=${BUILD_JOBS:-$(nproc)}
  cmd="$cmd -p 1 -parallel $(( jobs > 4 ? jobs / 4 : 1 ))"
elif [ "$test_redis" != "" ]; then
  # Tests share a single external redis instance, so run packages serially.
  cmd="$cmd -p 1"
fi

cmd="$cmd -args"

if [ "$systest_args" != "" ]; then
    cmd="$cmd $systest_args"
fi

cmd="$cmd --"

if [ "$test_state_scheme" != "" ]; then
    cmd="$cmd --test_state_scheme=$test_state_scheme --test_loglevel=8"
else
    cmd="$cmd --test_loglevel=8" # Use error log level, which is the value 8 in the slog level enum for tests.
fi

if [ "$consensus_execution_in_same_process_use_rpc" == true ]; then
    cmd="$cmd --consensus_execution_in_same_process_use_rpc=true"
fi

if [ "$test_mel" == true ]; then
    cmd="$cmd --test_mel=true"
fi

if [ "$test_database_engine" != "" ]; then
    cmd="$cmd --test_database_engine=$test_database_engine"
fi

if [ "$test_redis" != "" ]; then
    cmd="$cmd --test_redis=$test_redis"
fi

if [ "$log" == true ]; then
    cmd="$cmd > >(stdbuf -oL tee -a full.log | grep -vE \"DEBUG|TRACE|INFO|seal\")"
else
    cmd="$cmd | grep -vE \"DEBUG|TRACE|INFO|seal\""
fi

echo ""
echo "$cmd"

if ! eval "$cmd"; then
  exit 1
fi
