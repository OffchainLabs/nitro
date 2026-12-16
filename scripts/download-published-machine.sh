#!/usr/bin/env bash
# Downloads the newest consensus machine the Dockerfile ships into target/machines/<module root>,
# where systest's WithPublishedMachine deploys and validates. Does nothing once it's there.
# --print prints the release's tag and module root instead.

set -euo pipefail

cd "$(dirname "$0")/.."
root=$(pwd)
# A pre-release such as consensus-v61-rc.2 is skipped, as in systest's published.go.
release=$(scripts/extract-dockerfile-module-roots.sh Dockerfile | awk '$1 ~ /^consensus-v[0-9]+(\.[0-9]+)*$/' | tail -n 1)
if [ -z "$release" ]; then
	echo "no released consensus machine in the Dockerfile" >&2
	exit 1
fi
read -r tag module_root <<<"$release"
# The validation server loads a root only from a directory named by its lowercase hex.
module_root=$(printf '%s' "$module_root" | tr '[:upper:]' '[:lower:]')
if [ "${1:-}" = --print ]; then
	echo "$tag $module_root"
	exit 0
fi

dest="target/machines/$module_root"
if [ -f "$dest/machine.v2.wavm.br" ] && [ -f "$dest/replay.wasm" ]; then
	exit 0
fi

# download-machine.sh writes into its working directory and leaves a `latest` link there, which
# must not replace the locally built target/machines/latest.
# Staging beside dest makes the final mv a rename. An interrupted run then leaves no partial machine
# for the skip check above to accept.
mkdir -p target/machines
tmp=$(mktemp -d "$root/target/machines/.tmp.XXXXXX")
trap 'rm -r -f "$tmp"' EXIT
(cd "$tmp" && "$root/scripts/download-machine.sh" "$tag" "$module_root")
rm -r -f "$dest"
mv "$tmp/$module_root" "$dest"
