#!/usr/bin/env bash
set -euo pipefail

tag="$1"
module_root="$2"
repo="${3:-OffchainLabs/nitro}"
token=""

if [ "$repo" = "OffchainLabs/nitro-private" ]; then
	token="$(cat "${GH_TOKEN_FILE:-/run/secrets/gh_token}" 2>/dev/null | tr -d '[:space:]' || true)"
	if [ -z "$token" ]; then
		repo="OffchainLabs/nitro"
	fi
fi

mkdir "$module_root"
# rm stops the script on a real latest directory, where ln -sfn would put the link inside it.
rm -f latest
ln -s "$module_root" latest
cd "$module_root"
echo "$module_root" > module-root.txt

machine_wasms=(replay.wasm forward.wasm host_io.wasm program_exec.wasm soft-float.wasm user_host.wasm wasi_stub.wasm)

if [ "$repo" = "OffchainLabs/nitro" ]; then
	url_base="https://github.com/$repo/releases/download/$tag"
	retry=(--retry 15 --retry-delay 10 --retry-all-errors --speed-limit 1024 --speed-time 30)

	# Probe each asset first because a GET with --retry-all-errors retries a 404 for minutes.
	status_of() {
		curl -LI --no-progress-meter "${retry[@]}" "$url_base/$1" -o /dev/null -w '%{http_code}'
	}

	if [ "$(status_of machine.v2.wavm.br)" -eq 404 ]; then
		echo "ERROR: machine.v2.wavm.br not found in $repo release $tag" >&2
		exit 1
	fi
	curl -fLO --no-progress-meter "${retry[@]}" "$url_base/machine.v2.wavm.br"

	for asset in "${machine_wasms[@]}"; do
		if [ "$(status_of "$asset")" -ne 404 ]; then
			curl -fLO --no-progress-meter "${retry[@]}" "$url_base/$asset"
		fi
	done

else
	if [ -z "$token" ]; then
		echo "ERROR: $repo requires a GitHub token; mount one as a BuildKit secret with id=gh_token (e.g., --mount=type=secret,id=gh_token,required=false)" >&2
		exit 1
	fi
	api="https://api.github.com/repos/$repo/releases"

	release_json="$(curl -fsSL --retry 3 \
		-H "Authorization: Bearer $token" \
		-H "Accept: application/vnd.github+json" \
		"$api/tags/$tag")"

	asset_id_for() {
		printf '%s' "$release_json" | jq -r --arg n "$1" '(.assets // [])[] | select(.name==$n) | .id' | head -n1
	}

	download_asset() {
		local name="$1" asset_id="$2"
		curl -fsSL --retry 3 \
			-H "Authorization: Bearer $token" \
			-H "Accept: application/octet-stream" \
			-o "$name" \
			"$api/assets/$asset_id"
	}

	machine_id="$(asset_id_for machine.v2.wavm.br)"
	if [ -z "$machine_id" ]; then
		echo "ERROR: machine.v2.wavm.br not found in $repo release $tag" >&2
		exit 1
	fi
	download_asset machine.v2.wavm.br "$machine_id"

	for asset in "${machine_wasms[@]}"; do
		replay_id="$(asset_id_for "$asset")"
		if [ -n "$replay_id" ]; then
			download_asset "$asset" "$replay_id"
		fi
	done
fi
