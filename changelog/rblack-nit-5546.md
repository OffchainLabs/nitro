### Fixed
- `make init-submodules` and `make check-submodules` now resolve the parent pre-push guard where git looks for it, so a linked worktree no longer gets an inert hook or a spurious `HOOK-MISSING`
- The installed guard now finds the check script in the tree being pushed instead of a path fixed at install time
