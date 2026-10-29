#!/usr/bin/env bash
# Smoke tests for scripts/check-version-drift.sh: each checked copy, edited to
# drift, must fail the check. Runs against copies of this repo's own files.
set -euo pipefail

script_dir=$(cd "$(dirname "$0")" && pwd)
repo=$(dirname "$script_dir")
check="$script_dir/check-version-drift.sh"
files=(Dockerfile Makefile go.mod .nvmrc rust-toolchain.toml)

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

failures=0

# expect <name> <pass|fail> <text the output must contain> [<file> <sed expression>]
expect() {
  local name=$1 want=$2 text=$3 file=${4:-} expr=${5:-} dir output got
  dir=$(mktemp -d "$tmp/case.XXXXXX")
  for f in "${files[@]}"; do cp "$repo/$f" "$dir/"; done
  if [[ -n $file ]]; then
    sed -e "$expr" "$dir/$file" > "$dir/$file.new"
    # An edit that no longer applies would test the unedited files.
    if cmp -s "$dir/$file" "$dir/$file.new"; then
      echo "FAIL: $name: '$expr' changes nothing in $file" >&2
      failures=$((failures + 1))
      return
    fi
    mv "$dir/$file.new" "$dir/$file"
  fi
  if output=$("$check" "$dir" 2>&1); then got=pass; else got=fail; fi
  if [[ $got == "$want" && $output == *"$text"* ]]; then
    echo "PASS: $name"
  else
    echo "FAIL: $name: got $got, want $want with '$text' in:" >&2
    echo "$output" >&2
    failures=$((failures + 1))
  fi
}

expect "repo files agree" pass "matches"
expect "rustup toolchain drifts" fail "has 1.0.0" \
  Dockerfile 's/--default-toolchain [0-9.]*/--default-toolchain 1.0.0/'
expect "last rust image drifts" fail "has 1.0.0" \
  Dockerfile 's/^FROM rust:[0-9.]*-\(.*AS prover-builder-stripped\)$/FROM rust:1.0.0-\1/'
expect "node image major drifts" fail "has 1, but .nvmrc" \
  Dockerfile 's/^FROM node:[0-9.]*/FROM node:1.0.0/'
expect "Makefile Go toolchain drifts" fail "Makefile:" \
  Makefile 's/^go_toolchain := go[0-9.]*/go_toolchain := go1.0.0/'
expect "Go tarball minor drifts" fail "has 1.0, but go.mod" \
  Dockerfile 's|golang.org/dl/go[0-9.]*\.linux-|golang.org/dl/go1.0.0.linux-|'
expect "Go tarball patch differs" pass "matches go.mod" \
  Dockerfile 's|golang.org/dl/go\([0-9]*\.[0-9]*\)\.[0-9]*\.linux-|golang.org/dl/go\1.999.linux-|'
expect "commented-out copy is ignored" pass "matches go.mod" \
  Dockerfile $'$a\\\n# RUN curl -fL https://golang.org/dl/go1.0.0.linux-amd64.tar.gz'
expect "golang image minor drifts" fail "has 1.0, but go.mod" \
  Dockerfile 's/^FROM golang:[0-9.]*-/FROM golang:1.0-/'
expect "rust-toolchain.toml bumped alone" fail "but rust-toolchain.toml pins 99.0.0" \
  rust-toolchain.toml 's/^channel = ".*"/channel = "99.0.0"/'
toolchain=$(sed -n 's/^toolchain go//p' "$repo/go.mod")
expect "go.mod's go line stands in for a dropped toolchain line" pass ": $toolchain matches go.mod" \
  go.mod "/^toolchain /d; s/^go .*/go $toolchain/"
expect "toolchain line unreadable" fail "Cannot read the version pinned in go.mod" \
  go.mod 's/^toolchain go/toolchain gox/'
expect "copy changes form" fail "No line in Makefile matches" \
  Makefile 's/^go_toolchain := /go_toolchain = /'
expect "pin unreadable" fail "Cannot read the version pinned in .nvmrc" \
  .nvmrc 's/.*/lts/'

if [[ $failures -ne 0 ]]; then
  echo "$failures check-version-drift.sh smoke test(s) failed" >&2
  exit 1
fi
echo "All check-version-drift.sh smoke tests passed"
