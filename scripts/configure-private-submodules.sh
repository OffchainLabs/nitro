#!/bin/sh
# Sync OffchainLabs -private URL rewrites to match .private-submodules.conf
# when origin is OffchainLabs/nitro-private, or clear them otherwise.
#
# Each insteadOf is keyed on the URL as it appears in .gitmodules.
# CodeStar-connected CodeBuild injects "x-access-token:<ghs>@" into those
# URLs before this script runs; a rule keyed on the clean form would not
# match the credentialed URL (insteadOf is literal prefix).
#
# POSIX-compatible so it runs under bash (GitHub Actions), dash (CodeBuild),
# and make's default shell.
#
# KEEP THE CONF PARSER IN SYNC with the inline copies in
# scripts/check-submodules.sh, .github/actions/init-submodules/action.yml,
# and .github/workflows/submodule-pin-check.yml (which stays inline
# deliberately: pull_request_target must not run parser code from HEAD).

set -eu

# shellcheck source=scripts/lib-private-submodules.sh
# shellcheck disable=SC1091  # CI runs shellcheck without -x, so it cannot follow the source.
. "$(dirname "$0")/lib-private-submodules.sh"

CONF=".private-submodules.conf"

# Check origin before touching config so unrelated forks are a true
# no-op — we do not want to delete a developer's own OffchainLabs/*-private
# insteadOf rules on those. rc=2 is "no such remote" (fresh clones);
# anything else is a real git failure and must surface.
# 2>&1 folds stderr into the captured output so the error branch can
# include git's own diagnostic without a second invocation.
rc=0
output=$(git remote get-url origin 2>&1) || rc=$?
case "$rc" in
  0) remote_url="$output" ;;
  2)
    echo "$(basename "$0"): no 'origin' remote set; skipping private-fork rewrites." >&2
    exit 0
    ;;
  *)
    echo "ERROR: git remote get-url origin failed (rc=$rc): $output" >&2
    exit 1
    ;;
esac
origin_owner_repo=$(normalize_github_url "$remote_url")
if [ "$origin_owner_repo" != "offchainlabs/nitro-private" ]; then
  echo "$(basename "$0"): origin is '${remote_url}', not OffchainLabs/nitro-private; skipping private-fork rewrites." >&2
  exit 0
fi

if [ ! -f "$CONF" ]; then
  echo "ERROR: $CONF not found (cwd=$(pwd)). Run this script from the repo root." >&2
  exit 1
fi
if [ ! -f .gitmodules ]; then
  echo "ERROR: .gitmodules not found (cwd=$(pwd)). Run this script from the repo root." >&2
  exit 1
fi

repo_root=$(pwd -P)
hook_script="${repo_root}/scripts/pre-push-private-check.sh"

# detect_prefers_ssh sets `prefers_ssh` to 0 or 1 — see lib for rationale.
# When 1 we fold both public URL forms as multi-valued insteadOf on the
# SSH-private base key and aim pushurl at SSH-private, so a dev with a
# global HTTPS→SSH rewrite keeps using SSH auth without being shadowed by
# a more-specific HTTPS→HTTPS-private rule. CI has no such global rule
# → prefers_ssh=0. The explicit default here matches the lib's own
# initial assignment and makes the variable's existence obvious to
# readers (and to static analyzers).
prefers_ssh=0
detect_prefers_ssh

# warn_guard_not_installed <what-failed>
# Shared so both install failures describe the same resulting state the same way.
warn_guard_not_installed() {
  echo "WARNING: $1." >&2
  echo "         The pre-push guard is not installed, so pushes from this checkout are" >&2
  echo "         unguarded and 'make check-submodules' will keep reporting it." >&2
  echo "         Make that path writable, then re-run 'make init-submodules'." >&2
}

# install_pre_push_hook <target-hook-path>
#
# Writes a shell hook that locates pre-push-private-check.sh in the tree being
# pushed and execs it. If an existing hook is present and wasn't installed by
# us (no sentinel), skip with a warning rather than clobber a developer's own
# hook — they can integrate the check manually by sourcing / calling it.
install_pre_push_hook() {
  tgt_hook=$1
  tgt_hooks_dir=$(dirname "$tgt_hook")
  sentinel="# nitro-private: pre-push-private-check"

  # Not fatal: the hook resolves the script from whichever tree is pushed.
  if [ ! -x "$hook_script" ]; then
    echo "WARNING: $hook_script is missing or not executable; the guard will not" >&2
    echo "         run for pushes from this checkout until that is fixed." >&2
  fi

  # Warn for the same reason the write failure below does: a hooks dir we
  # cannot create must not strand the run with the routing half applied.
  # Something already at the path is a different fault and stays fatal —
  # shell cannot read errno, so it is separated by testing after mkdir fails.
  if ! mkdir -p "$tgt_hooks_dir" 2>/dev/null; then
    if [ -e "$tgt_hooks_dir" ] || [ -L "$tgt_hooks_dir" ]; then
      echo "ERROR: $tgt_hooks_dir exists and is not a directory." >&2
      return 1
    fi
    warn_guard_not_installed "could not create $tgt_hooks_dir"
    return 0
  fi

  if [ -e "$tgt_hook" ] && ! grep -qF "$sentinel" "$tgt_hook" 2>/dev/null; then
    echo "WARNING: $tgt_hook exists and wasn't installed by this script; leaving it alone." >&2
    echo "         To re-enable the guard, call scripts/pre-push-private-check.sh from your" >&2
    echo "         hook, resolved against 'git rev-parse --show-toplevel' rather than a fixed path." >&2
    return 0
  fi

  # Write atomically (tmp + mv) so a killed script never leaves a
  # half-written hook that would break all future pushes.
  tmp="${tgt_hook}.tmp.$$"
  write_rc=0
  # Suppressed so the shell's own redirect error is not a second message for
  # the failure warned about below; ahead of the redirect because zsh reports
  # a failed one to whatever stderr the left-to-right pass has open by then.
  cat 2>/dev/null > "$tmp" <<EOF || write_rc=$?
#!/bin/sh
$sentinel
# Installed by scripts/configure-private-submodules.sh.
# Blocks accidental pushes to public OffchainLabs remotes from a
# -private workspace. See the target script for the bypass knobs.
#
# Resolved at push time, not baked in: every worktree shares this one hook, so
# a fixed path would run some other tree's guard. Superproject first, which is
# the workspace when the push comes from a submodule.
for _top in \\
  "\$(git rev-parse --show-superproject-working-tree 2>/dev/null)" \\
  "\$(git rev-parse --show-toplevel 2>/dev/null)"
do
  [ -n "\$_top" ] && [ -x "\$_top/scripts/pre-push-private-check.sh" ] || continue
  exec "\$_top/scripts/pre-push-private-check.sh" "\$@"
done

# Inert in the unrelated trees a machine-wide core.hooksPath drags in; refused
# inside a nitro-private workspace, where silence would drop the guard.
_origin=\$(git config --get remote.origin.url 2>/dev/null | tr '[:upper:]' '[:lower:]')
case "\${_origin%/}" in
  *offchainlabs/nitro-private|*offchainlabs/nitro-private.git)
    echo "pre-push: scripts/pre-push-private-check.sh not found in this workspace; refusing." >&2
    echo "  Restore it, or bypass with 'git push --no-verify'." >&2
    exit 1
    ;;
esac
exit 0
EOF
  # A hooks dir we cannot write — root-owned, most likely — must not take the
  # rest of the run down with it; check-submodules reports the gap afterwards.
  if [ "$write_rc" -ne 0 ] || ! chmod +x "$tmp" 2>/dev/null || ! mv "$tmp" "$tgt_hook" 2>/dev/null; then
    warn_guard_not_installed "could not install the pre-push guard at $tgt_hook"
    rm -f "$tmp" 2>/dev/null || :
    return 0
  fi
}

# Parent-scope hook: protects the nitro-private repo itself from an
# accidental push to OffchainLabs/nitro. Submodule-scope hooks are
# installed inside the submodule loop below (only reachable once the
# submodule has been initialized).
parent_hook=$(parent_pre_push_hook_path)
install_pre_push_hook "$parent_hook"

# Clear only the insteadof keys we manage, not the whole url.<base> section
# (which may hold unrelated keys like pushInsteadOf). Input-file checks
# above run first: clearing rules then aborting would let the next
# `git submodule update` silently fall back to the public URL.
# rc=1 is "no matches" (expected); anything else must surface.
rc=0
existing=$(git config --get-regexp '^url\..*OffchainLabs/.+-private\.git.*\.insteadof$') || rc=$?
if [ "$rc" -ne 0 ] && [ "$rc" -ne 1 ]; then
  echo "ERROR: git config read failed (rc=$rc) while scanning insteadof rules" >&2
  exit 1
fi
while IFS= read -r line; do
  [ -z "$line" ] && continue
  key=${line%% *}
  # rc=5 is "no such section/key" — expected if a concurrent run already
  # removed it. Anything else is a real git-config error.
  rc=0
  git config --unset-all "$key" || rc=$?
  case "$rc" in
    0|5) ;;
    *)
      echo "ERROR: Failed to unset stale rewrite '$key' (rc=$rc)" >&2
      exit 1
      ;;
  esac
done <<EOF
$existing
EOF

# Broad parent-local HTTPS→SSH rewrite extending SSH routing to every
# submodule (not just conf-listed -private ones), for SSO setups whose
# only SSH signal is the origin clone. Cleanup is value-pattern scoped
# so a developer's other values on the same key survive; redundant with
# a global rule is harmless. rc=5 is "no such key"; rc=1 covers older
# git's "no value matched".
broad_key='url.git@github.com:.insteadof'
rc=0
git config --unset-all "$broad_key" '^https://github\.com/$' || rc=$?
case "$rc" in
  0|1|5) ;;
  *)
    echo "ERROR: Failed to clear stale broad HTTPS→SSH rewrite (rc=$rc)" >&2
    exit 1
    ;;
esac
if [ "$prefers_ssh" = "1" ]; then
  if ! git config --add "$broad_key" 'https://github.com/'; then
    echo "ERROR: Failed to add broad HTTPS→SSH rewrite at parent scope" >&2
    exit 1
  fi
fi

conf_list=" "
while IFS= read -r repo || [ -n "$repo" ]; do
  repo=${repo#"${repo%%[![:space:]]*}"}
  repo=${repo%"${repo##*[![:space:]]}"}
  case "$repo" in ''|'#'*) continue;; esac
  case "$repo" in
    *[!A-Za-z0-9._-]*|[!A-Za-z0-9]*)
      echo "ERROR: Invalid entry in $CONF: '${repo}'" >&2
      exit 1
      ;;
    *-private)
      echo "ERROR: $CONF entries must not include the -private suffix: '${repo}'" >&2
      exit 1
      ;;
  esac
  conf_list="${conf_list}${repo} "
done < "$CONF"

if ! keys=$(git config --file .gitmodules --name-only --get-regexp '^submodule\..+\.url$'); then
  echo "ERROR: Failed to enumerate submodules from .gitmodules" >&2
  exit 1
fi
while IFS= read -r key; do
  [ -z "$key" ] && continue
  name=${key#submodule.}
  name=${name%.url}
  # A corrupted .gitmodules with a .path but no .url would otherwise leave
  # $url="" and silently skip private rewrites for that entry.
  rc=0
  url=$(git config --file .gitmodules --get "submodule.${name}.url") || rc=$?
  if [ "$rc" -ne 0 ] || [ -z "$url" ]; then
    echo "ERROR: Failed to read submodule.${name}.url from .gitmodules (rc=$rc)" >&2
    exit 1
  fi
  rc=0
  path=$(git config --file .gitmodules --get "submodule.${name}.path") || rc=$?
  if [ "$rc" -ne 0 ] || [ -z "$path" ]; then
    echo "ERROR: Failed to read submodule.${name}.path from .gitmodules (rc=$rc)" >&2
    exit 1
  fi

  # Probe once; both the apply and cleanup branches below need to know
  # whether the submodule has a working git dir (file-gitlink or dir).
  submodule_initialized=0
  if [ -e "$path/.git" ] && git -C "$path" rev-parse --git-dir >/dev/null 2>&1; then
    submodule_initialized=1
  fi

  # Mirror the broad HTTPS→SSH rewrite into each submodule's own config:
  # parent-local config is invisible to git run from inside a submodule,
  # so without this a later fetch from e.g. brotli/ falls back to HTTPS.
  # Runs before the OffchainLabs filter so non-conf, non-OCL submodules
  # are covered too. Value-pattern cleanup preserves unrelated entries.
  if [ "$submodule_initialized" = "1" ]; then
    rc=0
    git -C "$path" config --unset-all "$broad_key" '^https://github\.com/$' || rc=$?
    case "$rc" in
      0|1|5) ;;
      *)
        echo "ERROR: Failed to clear stale broad HTTPS→SSH rewrite in '$path' (rc=$rc)" >&2
        exit 1
        ;;
    esac
    if [ "$prefers_ssh" = "1" ]; then
      if ! git -C "$path" config --add "$broad_key" 'https://github.com/'; then
        echo "ERROR: Failed to add broad HTTPS→SSH rewrite in '$path'" >&2
        exit 1
      fi
    fi
  fi

  case "$url" in
    *OffchainLabs/*) ;;
    *) continue ;;
  esac

  after=${url##*OffchainLabs/}
  repo_seg=${after%%/*}
  repo=${repo_seg%.git}
  case "$repo" in
    *-private) continue ;;
  esac

  prefix=${url%"OffchainLabs/$repo_seg"*}
  suffix=${url#"${prefix}OffchainLabs/$repo_seg"}
  case "$suffix" in
    .git*) tail=${suffix#.git} ;;
    *)     tail=$suffix ;;
  esac
  new_url="${prefix}OffchainLabs/${repo}-private.git${tail}"

  # Cover the bare SSH form too. The insteadOf rule above only matches
  # URLs starting with the .gitmodules prefix (HTTPS in practice), so a
  # developer or tool that adds an SSH remote — e.g., `git remote add
  # upstream git@github.com:OffchainLabs/<repo>.git` — would otherwise
  # bypass the rewrite entirely. SSH URLs don't get the CodeBuild
  # x-access-token injection the HTTPS prefix/suffix logic handles, so
  # the pair is fixed.
  ssh_public="git@github.com:OffchainLabs/${repo}.git"
  ssh_private="git@github.com:OffchainLabs/${repo}-private.git"

  case "$conf_list" in
    *" $repo "*) in_conf=1 ;;
    *)           in_conf=0 ;;
  esac

  # Under prefers_ssh=1 the HTTPS-public URL is routed through the
  # SSH-private base key (so both insteadOf values and pushurl hit SSH
  # auth); under prefers_ssh=0 they stay on their own HTTPS-private base
  # key and HTTPS auth. See detect_prefers_ssh in the lib.
  if [ "$prefers_ssh" = "1" ]; then
    https_target=$ssh_private
    pushurl_target=$ssh_private
  else
    https_target=$new_url
    pushurl_target=$new_url
  fi

  if [ "$in_conf" = "1" ]; then
    # --add here serves two purposes: (1) under prefers_ssh=1 both values
    # land on the same base key (multi-valued), (2) under prefers_ssh=0
    # it behaves like a single-value set because the top-level cleanup
    # sweep already cleared the key. Parent scope is cleared there;
    # submodule scope is cleared below.
    if ! git config --add "url.${https_target}.insteadOf" "$url"; then
      echo "ERROR: Failed to configure HTTPS→-private rewrite for submodule '${name}'" >&2
      exit 1
    fi
    if ! git config --add "url.${ssh_private}.insteadOf" "$ssh_public"; then
      echo "ERROR: Failed to configure SSH→-private rewrite for submodule '${name}'" >&2
      exit 1
    fi
    # Parent-local insteadOf isn't visible to git operations run from
    # within the submodule (those use submodule-local + global config
    # only), so without a rule at submodule scope an in-tree push or
    # fetch silently targets the public remote. pushurl is
    # belt-and-suspenders: even if the rewrite is later cleared, pushes
    # still target -private rather than falling back to public.
    if [ "$submodule_initialized" = "1" ]; then
      # Wipe existing submodule-scope insteadOf values first: a previous
      # run under the opposite prefers_ssh setting may have left the base
      # key populated, and `--add` would then append to a stale entry.
      # rc=5 is "no such key" (expected).
      for base_key in "url.${new_url}.insteadOf" "url.${ssh_private}.insteadOf"; do
        rc=0
        git -C "$path" config --unset-all "$base_key" || rc=$?
        case "$rc" in 0|5) ;;
          *) echo "ERROR: Failed to clear '$base_key' in '$path' (rc=$rc)" >&2; exit 1 ;;
        esac
      done
      if ! git -C "$path" config --add "url.${https_target}.insteadOf" "$url"; then
        echo "ERROR: Failed to configure submodule-local HTTPS→-private rewrite for '${name}'" >&2
        exit 1
      fi
      if ! git -C "$path" config --add "url.${ssh_private}.insteadOf" "$ssh_public"; then
        echo "ERROR: Failed to configure submodule-local SSH→-private rewrite for '${name}'" >&2
        exit 1
      fi
      if ! git -C "$path" config remote.origin.pushurl "$pushurl_target"; then
        echo "ERROR: Failed to set remote.origin.pushurl for '${name}'" >&2
        exit 1
      fi
      # The submodule's own hooks live under its git-dir (typically
      # .git/modules/<name>/hooks/ for a normal submodule). The guard
      # runs when a dev invokes `git push` from inside the submodule —
      # where parent-scope pushurl and insteadOf rules are invisible, so
      # a cleared submodule-scope rewrite would otherwise send the push
      # to the public remote without any warning.
      rc=0
      sub_git_dir=$(git -C "$path" rev-parse --git-dir 2>&1) || rc=$?
      if [ "$rc" -ne 0 ]; then
        echo "ERROR: git -C '$path' rev-parse --git-dir failed (rc=$rc): $sub_git_dir" >&2
        exit 1
      fi
      case "$sub_git_dir" in
        /*) ;;
        *) sub_git_dir="${repo_root}/${path}/${sub_git_dir}" ;;
      esac
      install_pre_push_hook "${sub_git_dir}/hooks/pre-push"
    fi
  elif [ "$submodule_initialized" = "1" ]; then
    # Not in conf: drop any submodule-local rule / pushurl we may have
    # set on a previous run, so removing an entry actually stops routing
    # through the -private remote. --unset-all (not --unset) so the
    # multi-valued SSH-base key written under prefers_ssh=1 is fully
    # cleared. rc=5 is "no such key" (expected).
    for stale_key in "url.${new_url}.insteadOf" "url.${ssh_private}.insteadOf"; do
      rc=0
      git -C "$path" config --unset-all "$stale_key" || rc=$?
      case "$rc" in
        0|5) ;;
        *)
          echo "ERROR: Failed to unset '$stale_key' in '${path}' (rc=$rc)" >&2
          exit 1
          ;;
      esac
    done
    # Only clear pushurl if it still points at a -private URL form we
    # would have written (either HTTPS-private or SSH-private, depending
    # on whether prefers_ssh was set on the run that planted it). Leave
    # unrelated values (e.g., a developer's manual override) untouched.
    rc=0
    cur_pushurl=$(git -C "$path" config --get remote.origin.pushurl) || rc=$?
    case "$rc" in
      0)
        if [ "$cur_pushurl" = "$new_url" ] || [ "$cur_pushurl" = "$ssh_private" ]; then
          rc2=0
          git -C "$path" config --unset remote.origin.pushurl || rc2=$?
          case "$rc2" in
            0|5) ;;
            *)
              echo "ERROR: Failed to unset remote.origin.pushurl in '${path}' (rc=$rc2)" >&2
              exit 1
              ;;
          esac
        fi
        ;;
      1|5) ;;
      *)
        echo "ERROR: git config read failed (rc=$rc) reading remote.origin.pushurl in '${path}'" >&2
        exit 1
        ;;
    esac
  fi
done <<EOF
$keys
EOF
