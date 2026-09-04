#!/bin/sh
# CI-only. Invoked by .github/actions/init-submodules and .github/buildspec.yml;
# do not run locally. For dev use `make init-submodules`, which goes through
# scripts/configure-private-submodules.sh (no in-tree .gitmodules rewrite).
#
# Rewrites OffchainLabs/* submodule URLs to their -private variants for
# repos listed in .private-submodules.conf, optionally embeds GITHUB_TOKEN
# into github.com URLs for auth, then syncs + updates submodules.
#
# The token is baked into the URL (not a credential helper) so it's
# naturally inherited by the git subprocesses that clone/fetch inside
# each submodule — no GIT_CONFIG_PARAMETERS propagation or helper-chain
# fighting required. .gitmodules is restored on exit.

set -eu

# A newly created App installation token is briefly rejected for a repo it is
# scoped to, and accepted about a second later: 2 failures in 320 probes. Git
# retries a failed submodule clone once, ~300ms after the first attempt, and
# fails the same way, so the job stops with "Repository not found".
#
# Delays double from 1s and stop at 8s, so five retries span 23s.
retry_attempts=6
retry_max_delay=8

retry() {
  _n=0
  _delay=1
  while :; do
    if "$@"; then
      [ "$_n" -gt 0 ] && echo "recovered after $_n retry(ies)" >&2
      return 0
    fi
    _n=$((_n + 1))
    [ "$_n" -ge "$retry_attempts" ] && return 1
    sleep "$_delay"
    _delay=$((_delay * 2))
    [ "$_delay" -gt "$retry_max_delay" ] && _delay=$retry_max_delay
  done
}

if [ ! -f .gitmodules ]; then
  echo "ERROR: .gitmodules not found (cwd=$(pwd))." >&2
  exit 1
fi

backup=$(mktemp)
cp .gitmodules "$backup"
trap 'cp "$backup" .gitmodules; rm -f "$backup"' EXIT INT TERM

edit() {
  sed "$@" .gitmodules > .gitmodules.tmp && mv .gitmodules.tmp .gitmodules
}

if [ -f .private-submodules.conf ]; then
  while IFS= read -r repo || [ -n "$repo" ]; do
    repo=${repo#"${repo%%[![:space:]]*}"}
    repo=${repo%"${repo##*[![:space:]]}"}
    case "$repo" in ''|'#'*) continue;; esac
    case "$repo" in
      *[!A-Za-z0-9._-]*|[!A-Za-z0-9]*|*-private)
        echo "ERROR: invalid entry in .private-submodules.conf: '$repo'" >&2
        exit 1
        ;;
    esac
    edit "s|OffchainLabs/${repo}\.git|OffchainLabs/${repo}-private.git|g"
  done < .private-submodules.conf
fi

if [ -n "${GITHUB_TOKEN:-}" ]; then
  edit "s|https://github.com/|https://x-access-token:${GITHUB_TOKEN}@github.com/|g"
  edit "s|git@github.com:|https://x-access-token:${GITHUB_TOKEN}@github.com/|g"
fi

git submodule sync --recursive

# Wait for the token to be honored before cloning anything. ls-remote issues the
# same ref request a clone starts with, so it is the smallest operation that can
# tell whether the token is accepted yet. Gating here rather than retrying the
# clones below keeps auth failures separate: once this passes, anything the
# clones report is a different problem.
if [ -n "${GITHUB_TOKEN:-}" ]; then
  private_urls=$(git config --file .gitmodules --get-regexp '^submodule\..*\.url$' \
    | awk '$2 ~ /-private\.git$/ {print $2}')
  # Check from outside this repo. actions/checkout writes an
  # http.<url>.extraheader holding the workflow token and scopes it to this
  # gitdir, and that header outranks the credentials in the URL. The workflow
  # token cannot read the -private repos, so a check run here 404s every time.
  # Submodule clones have their own gitdir and never see the header.
  preflight_dir=$(mktemp -d)
  while IFS= read -r url; do
    [ -z "$url" ] && continue
    # The token is embedded in the URL, so never print one unredacted.
    safe=$(printf '%s' "$url" | sed 's|//[^@]*@|//***@|')
    # git's own errors are left on stderr rather than suppressed: when a retry
    # recovers they are the record of what happened, and when it does not they
    # are more use than anything this script could say about them.
    if ! retry git -C "$preflight_dir" ls-remote "$url" HEAD >/dev/null; then
      echo "ERROR: ${safe} not reachable; see the git errors above." >&2
      exit 1
    fi
  done <<EOF
$private_urls
EOF
  rmdir "$preflight_dir"
fi

# Nothing here reads geth's test fixtures. `tests` is the name in
# go-ethereum/.gitmodules, not a path — a wrong key, or setting it before
# go-ethereum exists, silently no-ops.
git submodule update --init --filter=blob:none go-ethereum
if [ "${INIT_GETH_TESTDATA:-0}" != "1" ]; then
  git -C go-ethereum config submodule.tests.update none
  git -C go-ethereum config submodule.evm-benchmarks.update none
fi

git submodule update --init --recursive --filter=blob:none
