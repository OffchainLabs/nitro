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
# scoped to, and accepted a second or so later, as a 404. Any git request the
# updates make can draw it, not just the first, so the retry wraps the updates
# themselves rather than a probe ahead of them. Evidence in NIT-5639.
#
# The five sleeps between six attempts add 23s to the updates' own runtime.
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

# --force so that an attempt which cloned a submodule but died before checking
# it out is repaired by the next one. Without it the update sees the recorded
# commit already at HEAD and skips the checkout, leaving the tree empty.
update_submodules() {
  # Nothing here reads geth's test fixtures. `tests` is the name in
  # go-ethereum/.gitmodules, not a path — a wrong key, or setting it before
  # go-ethereum exists, silently no-ops.
  git submodule update --init --force --filter=blob:none go-ethereum || return 1
  if [ "${INIT_GETH_TESTDATA:-0}" != "1" ]; then
    git -C go-ethereum config submodule.tests.update none || return 1
    git -C go-ethereum config submodule.evm-benchmarks.update none || return 1
  fi
  git submodule update --init --force --recursive --filter=blob:none || return 1
}

# git's own errors are left on stderr rather than suppressed: when a retry
# recovers they are the record of what happened, and when it does not they are
# more use than anything this script could say about them.
if ! retry update_submodules; then
  echo "ERROR: submodule update failed; see the git errors above." >&2
  exit 1
fi
