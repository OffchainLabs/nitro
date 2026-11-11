#!/usr/bin/env bash
# Usage: promote.sh <record-s3-uri> <baseline-s3-prefix>
#   e.g. promote.sh s3://nitro-reth-bench/master/<commit>.json s3://nitro-reth-bench/baselines/<setup>/
set -euo pipefail
record=$1
prefix=${2%/}/

# Only records built from master become baselines; baselines/ allows a revert.
case "${record#s3://*/}" in
  */latest.json|*.compare.json) echo "promote a record, not $record" >&2; exit 1 ;;
  master/*|baselines/*) ;;
  *) echo "only master/ or baselines/ records can be promoted: $record" >&2; exit 1 ;;
esac

name=$(basename "$record")
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
aws s3 cp "$record" "$work/record.json"

# Report against the current baseline, if any. A refused compare stops the promotion.
bucket=${prefix#s3://}
bucket=${bucket%%/*}
key=${prefix#s3://"$bucket"/}latest.json
if head=$(aws s3api head-object --bucket "$bucket" --key "$key" 2>&1); then
  aws s3 cp "${prefix}latest.json" "$work/latest.json"
  arbreth-bench bench-compare "$work/latest.json" "$work/record.json" --out "$work/compare.json"
elif ! grep -q 'Not Found' <<<"$head"; then
  echo "$head" >&2
  exit 1
fi

# Keep the copy under its own name with its report, then make it the baseline.
aws s3 cp "$work/record.json" "${prefix}${name}"
if [ -f "$work/compare.json" ]; then
  aws s3 cp "$work/compare.json" "${prefix}${name%.json}.compare.json"
fi
aws s3 cp "$work/record.json" "${prefix}latest.json"
