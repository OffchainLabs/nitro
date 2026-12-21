#!/usr/bin/env bash
# Records a corpus of block-validation inputs and replays each one.
#
# The corpus is the differential oracle for changes to the validation runners:
# every recorded block is a self-contained input that jit and the arbitrator
# prover must both reproduce, so any divergence between two builds of a runner
# shows up as a failing replay rather than as a silent consensus difference.
#
# The recordings themselves are deliberately not committed. They are large, and
# UserWasms is keyed by wasm target, so a recording carrying only this machine's
# native target cannot be replayed elsewhere. Regenerate them where you need
# them; commit this script instead.
#
# Usage:
#   scripts/record-validation-corpus.sh [-o OUTPUT_DIR] [-r REGEX] [-p] [-s]
#
#   -o  output directory (default: target/recordings)
#   -r  test-name regex to record (default: ^TestRecordBlock)
#   -p  also replay through the arbitrator prover (slow, but the real oracle)
#   -s  skip recording and only replay what is already in the output directory
#
# Prerequisites: make test-go-deps build-replay-env build-jit [build-prover-bin]

set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
root="$PWD"

output_dir="$root/target/recordings"
regex='^TestRecordBlock'
tags='block_recording,block_recording_stylus'
run_prover=false
skip_record=false

while getopts ":o:r:ps" opt; do
	case "$opt" in
	o) output_dir="$(cd "$(dirname "$OPTARG")" && pwd)/$(basename "$OPTARG")" ;;
	r) regex="$OPTARG" ;;
	p) run_prover=true ;;
	s) skip_record=true ;;
	*)
		echo "usage: $0 [-o OUTPUT_DIR] [-r REGEX] [-p] [-s]" >&2
		exit 2
		;;
	esac
done

machine_dir="$root/target/machines/latest"
replay_wasm="$machine_dir/replay.wasm"
wavm_machine="$machine_dir/machine.v2.wavm.br"
jit_bin="$root/target/bin/jit"
prover_bin="$root/target/bin/prover"

require_file() {
	if [ ! -f "$1" ]; then
		echo "missing $1 — run '$2' first" >&2
		exit 1
	fi
}

require_file "$replay_wasm" "make build-replay-env"
require_file "$jit_bin" "make build-jit"
if [ "$run_prover" = true ]; then
	require_file "$prover_bin" "make build-prover-bin"
	require_file "$wavm_machine" "make build-replay-env"
fi

if [ "$skip_record" = false ]; then
	echo "recording $regex into $output_dir"
	# The recording tests sit behind build tags so they never run in the normal
	# suite. 'block_recording' carries the base corpus and the shared helpers;
	# 'block_recording_stylus' adds the contract-to-contract, error-path and
	# hostio recordings, which require the first tag as well. Both are passed
	# here because the corpus is only an oracle if it is the whole corpus.
	#
	# Flags after '--' are consumed by the tests' own FlagSet, not by
	# 'go test' (see util/testhelpers/flag).
	go test -tags "$tags" -run "$regex" -count 1 -timeout 30m ./system_tests/ -- \
		--recordBlockInputs.enable=true \
		--recordBlockInputs.WithBaseDir="$output_dir" \
		--recordBlockInputs.WithTimestampDirEnabled=false \
		--recordBlockInputs.WithBlockIdInFileNameEnabled=false
fi

shopt -s nullglob
inputs=("$output_dir"/*/block_inputs.json)
if [ ${#inputs[@]} -eq 0 ]; then
	echo "no recordings found under $output_dir" >&2
	exit 1
fi

# A recording is only usable as an oracle once it already agrees with the
# runners, so a replay failure here is a corpus problem, not a runner problem.
replay() {
	local label="$1" input="$2"
	shift 2
	if "$@" 2>&1 | grep -q "Computed state matches the expected one"; then
		return 0
	fi
	echo "  $label FAILED: $input" >&2
	return 1
}

failures=0
count=0
for input in "${inputs[@]}"; do
	name="$(basename "$(dirname "$input")")"
	count=$((count + 1))
	printf '%-48s' "$name"

	if replay jit "$input" "$jit_bin" --machine-dir "$machine_dir" --require-success json --inputs "$input"; then
		printf ' jit=ok'
	else
		printf ' jit=FAIL'
		failures=$((failures + 1))
	fi

	if [ "$run_prover" = true ]; then
		if replay prover "$input" "$prover_bin" "$wavm_machine" -b --json-inputs="$input"; then
			printf ' prover=ok'
		else
			printf ' prover=FAIL'
			failures=$((failures + 1))
		fi
	fi
	printf '\n'
done

echo
if [ "$failures" -ne 0 ]; then
	echo "$failures replay failure(s) across $count recording(s)" >&2
	exit 1
fi
echo "all $count recording(s) replayed successfully"
