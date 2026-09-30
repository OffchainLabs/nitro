#!/usr/bin/env bash
#
# Prints the named variable's value from versions.env. The script fails on an
# empty value because a caller would otherwise install an unpinned tool.

set -euo pipefail

name=${1:?usage: read-version.sh <VARIABLE>}
versions_file="$(dirname "$0")/../versions.env"
value=$(sed -n "s/^${name}=//p" "$versions_file")
if [[ -z "$value" ]]; then
    echo "$versions_file must set $name" >&2
    exit 1
fi
echo "$value"
