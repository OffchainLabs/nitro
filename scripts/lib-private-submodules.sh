#!/bin/sh
# Helpers shared across the nitro-private submodule-routing scripts.
# Source via `. "$(dirname "$0")/lib-private-submodules.sh"` — do not
# execute directly.
#
# Deliberately NOT factored into this lib:
#   - The .private-submodules.conf parser. It is re-implemented inline in
#     .github/workflows/submodule-pin-check.yml (which must not run code
#     from HEAD under pull_request_target) and keeping the other copies
#     inline too lets their validation rules stay on-screen alongside the
#     code that uses them.
#
# POSIX-compatible so it runs under bash, dash, and make's default shell.

# Shared so the installer, the checker and the installed hook cannot drift.
HOOK_SENTINEL='# nitro-private: pre-push-private-check'
# shellcheck disable=SC2034  # consumed by callers after sourcing.
GUARD_SCRIPT_REL='scripts/pre-push-private-check.sh'

# abspath <path> [base]
# git prints repo-relative paths whenever it can; base defaults to cwd.
abspath() {
  case "$1" in
    /*) printf '%s\n' "$1" ;;
    *)  printf '%s\n' "${2:-$(pwd -P)}/$1" ;;
  esac
}

# parent_pre_push_hook_path
# Where git looks for this repo's pre-push hook. Resolves against the current
# directory, so call it from the parent repo. `--git-path` rather than
# `--git-dir`/hooks because it follows core.hooksPath and, in a linked
# worktree, names the shared hooks dir.
parent_pre_push_hook_path() {
  _hook=$(git rev-parse --git-path hooks/pre-push) || return 1
  abspath "$_hook"
}

# submodule_pre_push_hook_path <submodule-path>
# A submodule is its own repository, not a linked worktree, so --git-path buys
# only core.hooksPath here — which is still what a global setting would lose.
submodule_pre_push_hook_path() {
  _sub=$1
  _sub_hook=$(git -C "$_sub" rev-parse --git-path hooks/pre-push) || return 1
  abspath "$_sub_hook" "$(abspath "$_sub")"
}

# hook_broken_exec_target <hook-path>
# Prints a hardcoded exec target that is no longer executable. Current wrappers
# resolve at push time, so a hit means a stale install from an older one.
hook_broken_exec_target() {
  _target=$(sed -n 's/^exec "\(\/[^"]*\)".*/\1/p' "$1" 2>/dev/null | head -1)
  [ -n "$_target" ] || return 1
  [ -x "$_target" ] && return 1
  printf '%s\n' "$_target"
}

# hook_sentinel_state <hook-path>
# 0 = ours, 1 = someone else's, 2 = absent, 3 = unreadable. 3 is split from 1
# because a hook we cannot read is a permissions problem, not a hook to respect.
hook_sentinel_state() {
  _h=$1
  [ -e "$_h" ] || return 2
  # Probed with test rather than read from grep's exit code: BSD grep -q
  # suppresses the diagnostic and answers 1 (not 2) for a directory, so the
  # unreadable case would pass for somebody else's hook on macOS only.
  if [ -d "$_h" ] || [ ! -r "$_h" ]; then
    printf 'ERROR: %s is not a readable file\n' "$_h" >&2
    return 3
  fi
  grep -qF "$HOOK_SENTINEL" "$_h" >/dev/null 2>&1 && return 0
  return 1
}

# normalize_github_url <url>
# Prints <owner>/<repo> (lowercased) for any GitHub-shaped URL we see in
# our submodules or origin remotes. Handles HTTPS, SSH, and the
# CodeStar-wrapped HTTPS form CodeBuild uses so origin checks classify
# a CodeBuild checkout as OffchainLabs, not external.
normalize_github_url() {
  printf '%s' "$1" | sed -E '
    s,^https?://([^@/]+@)?github\.com/,,
    s,^ssh://([^@]+@)?github\.com(:[0-9]+)?/,,
    s,^git@github\.com:,,
    s,^https?://([^@/]+@)?codestar-connections\.[^/]+\.amazonaws\.com/git-http/[^/]+/[^/]+/[^/]+/,,
    s,\.git$,,
    s,/+$,,
  ' | tr '[:upper:]' '[:lower:]'
}

# detect_prefers_ssh
# Sets `prefers_ssh=1` when the local environment indicates SSH is the
# preferred GitHub transport, using the first signal that matches:
#
#   1. `PREFER_SSH` env var — explicit override. `1`/`true`/`yes` forces
#      SSH; `0`/`false`/`no` forces HTTPS. Case-insensitive. Skips the
#      remaining checks either way.
#   2. A higher-scope (global/system, not local) insteadOf rule mapping
#      `https://github.com/` to `git@github.com:` — the classic "use SSH
#      for GitHub" convention.
#   3. `origin` URL scheme — if nitro-private itself was cloned over SSH
#      (`git@github.com:…` or `ssh://…`), the dev is already authing via
#      SSH to reach this repo, so private-submodule fetches should too.
#      This is the zero-config case for `ssh -A`-forwarded dev boxes.
#
# Write-side scripts use this to avoid shadowing a global HTTPS→SSH rule
# with a more-specific HTTPS→HTTPS-private rewrite (longest match wins,
# so our rule would otherwise force HTTPS auth on a dev set up for SSH),
# and to avoid prompting for HTTPS credentials on an SSH-only box.
#
# Local scope is skipped in the insteadOf scan because our own scripts
# may write an SSH-targeted local rule on a prior run; reading that back
# in as evidence would pin `prefers_ssh` on forever. `--show-scope`
# requires git ≥ 2.26; on older versions that scan is a no-op, leaving
# the origin-URL fallback to do the work.
#
# All three callers (configure / submodule-update / check) invoke this
# from the parent repo root, so the origin lookup always sees
# nitro-private's own origin — not a submodule's.
#
# shellcheck disable=SC2034  # prefers_ssh is consumed by callers after sourcing.
detect_prefers_ssh() {
  prefers_ssh=0
  case "${PREFER_SSH:-}" in
    1|true|TRUE|True|yes|YES|Yes)
      prefers_ssh=1
      return 0
      ;;
    0|false|FALSE|False|no|NO|No)
      return 0
      ;;
  esac
  _rc=0
  _rules=$(git config --show-scope --get-regexp '^url\..+\.insteadof$' 2>/dev/null) || _rc=$?
  if [ "$_rc" -ne 0 ] && [ "$_rc" -ne 1 ]; then
    return 0
  fi
  while IFS= read -r _line; do
    [ -z "$_line" ] && continue
    _scope=${_line%%	*}
    case "$_scope" in local) continue;; esac
    _rest=${_line#*	}
    _key=${_rest%% *}
    _val=${_rest#* }
    _base=${_key#url.}
    _base=${_base%.insteadof}
    case "$_base" in
      git@github.com:|ssh://git@github.com/|ssh://git@github.com/*)
        case "$_val" in
          https://github.com/|http://github.com/)
            prefers_ssh=1
            return 0
            ;;
        esac
        ;;
    esac
  done <<EOF
$_rules
EOF
  # Origin-URL fallback. rc=2 is "no such remote" (fresh/bare repro);
  # anything else (including permission errors) is left unhandled on
  # purpose — this is a best-effort signal and an obscure failure here
  # must not abort the caller's bootstrap. prefers_ssh stays 0 in those
  # cases, matching pre-fallback behaviour.
  _rc=0
  _origin=$(git remote get-url origin 2>/dev/null) || _rc=$?
  if [ "$_rc" -eq 0 ] && [ -n "$_origin" ]; then
    case "$_origin" in
      git@github.com:*|ssh://git@github.com/*|ssh://git@github.com:*)
        prefers_ssh=1
        return 0
        ;;
    esac
  fi
}
