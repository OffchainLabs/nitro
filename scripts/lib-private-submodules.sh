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

# Shared so the installer and the checker cannot drift on it.
HOOK_SENTINEL='# nitro-private: pre-push-private-check'

# hook_sentinel_state <hook-path>
# 0 = ours, 1 = someone else's, 2 = absent, 3 = unreadable, 4 = ours but not
# executable (git silently skips it), 5 = present but not a regular file.
# 3, 4 and 5 are distinct from 1 because a broken hook is not a hook to
# respect, and from 2 because reinstalling repairs only an absent one.
# Prints nothing: callers place their own text, which the table constrains.
hook_sentinel_state() {
  [ -e "$1" ] || return 2
  [ -f "$1" ] || return 5
  _rc=0
  grep -qF "$HOOK_SENTINEL" "$1" 2>/dev/null || _rc=$?
  case "$_rc" in
    0) [ -x "$1" ] || return 4
       return 0 ;;
    1) return 1 ;;
    *) return 3 ;;
  esac
}

# hook_broken_exec_target <hook-path> <this-checkout-guard-script>
# Prints a hardcoded exec target that doesn't match
# <this-checkout-guard-script> — the leading / is what keeps a templated
# "$_top/scripts/..." line from matching. Identity, not executability,
# decides staleness: a foreign target can still be executable.
hook_broken_exec_target() {
  _target=$(sed -n 's/^exec "\(\/[^"]*\)".*/\1/p' "$1" 2>/dev/null | head -1)
  [ -n "$_target" ] || return 1
  [ "$_target" = "$2" ] && return 1
  printf '%s\n' "$_target"
}

# parent_pre_push_hook_path
# Absolute path git will look up, resolved against the cwd — call it from the
# parent repo. `--git-path` not `--git-dir`/hooks: it follows core.hooksPath,
# and in a linked worktree it names the shared hooks dir rather than
# .git/worktrees/<name>/hooks, which git never reads.
parent_pre_push_hook_path() {
  _hook=$(git rev-parse --git-path hooks/pre-push) || return 1
  case "$_hook" in
    /*) ;;
    *) _hook="$(pwd -P)/${_hook}" ;;
  esac
  printf '%s\n' "$_hook"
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
