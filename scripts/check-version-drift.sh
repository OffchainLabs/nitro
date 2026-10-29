#!/usr/bin/env bash
#
# Fails when a copy of a pinned tool version disagrees with the file that pins
# it. A copy leaves this list once its consumer reads the pinning file instead.

set -euo pipefail

cd "${1:-$(dirname "$0")/..}"

drift=0

# pin <file> <sed expression printing the version>
pin() {
    local version
    version=$(sed -n "$2" "$1" | head -n 1)
    if [[ -z "$version" ]]; then
        echo "::error file=$1::Cannot read the version pinned in $1" >&2
        exit 1
    fi
    echo "$version"
}

# check <file> <regex capturing the version> <pinned version> <pinning file>
check() {
    local file=$1 re=$2 want=$3 source=$4 line got line_no=0 matches=0
    while IFS= read -r line || [[ -n $line ]]; do
        line_no=$((line_no + 1))
        [[ $line =~ ^[[:space:]]*# ]] && continue
        [[ $line =~ $re ]] || continue
        matches=$((matches + 1))
        got=${BASH_REMATCH[1]}
        if [[ $got == "$want" ]]; then
            echo "$file:$line_no: $got matches $source"
        else
            echo "::error file=$file,line=$line_no::$file:$line_no has $got, but $source pins $want"
            drift=1
        fi
    done < "$file"
    # A pattern that stops matching would otherwise pass without checking anything.
    if [[ $matches -eq 0 ]]; then
        echo "::error file=$file::No line in $file matches '$re'. Update $0 to the new form."
        drift=1
    fi
}

rust=$(pin rust-toolchain.toml 's/^channel[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p')
node=$(pin .nvmrc 's/^[[:space:]]*v\{0,1\}\([0-9][0-9]*\).*/\1/p')
# cmd/go drops the toolchain line when it would equal the go line.
if grep -q '^toolchain[[:space:]]' go.mod; then
    go=$(pin go.mod 's/^toolchain[[:space:]][[:space:]]*go\([0-9][0-9.]*\).*/\1/p')
else
    go=$(pin go.mod 's/^go[[:space:]][[:space:]]*\([0-9][0-9.]*\).*/\1/p')
fi

check Dockerfile '--default-toolchain[[:space:]]+([0-9.]+)' "$rust" rust-toolchain.toml
check Dockerfile '^FROM[[:space:]]+rust:([0-9.]+)-' "$rust" rust-toolchain.toml
check Dockerfile '^FROM[[:space:]]+node:([0-9]+)' "$node" .nvmrc
check Makefile '^go_toolchain[[:space:]]*:=[[:space:]]*go([0-9.]+)' "$go" go.mod
# Major.minor is enough because the Dockerfile's Go just downloads the Makefile's GOTOOLCHAIN.
check Dockerfile 'golang\.org/dl/go([0-9]+\.[0-9]+)[0-9.]*\.linux-' "${go%.*}" go.mod
check Dockerfile '^FROM[[:space:]]+golang:([0-9]+\.[0-9]+)' "${go%.*}" go.mod

exit "$drift"
