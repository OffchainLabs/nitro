### Fixed
- `make init-submodules` and `make check-submodules` now resolve the parent pre-push guard where git looks for it, so a linked worktree no longer gets an inert hook or a spurious `HOOK-MISSING`, and the installed hook execs the common checkout's copy of the check script rather than the checkout that happened to install it
