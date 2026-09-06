### Fixed
- `make check-submodules` now reports a pre-push guard that is someone else's (`HOOK-FOREIGN`) or unreadable (`HOOK-UNREADABLE`) as its own row, instead of reporting both as `HOOK-MISSING`
- `make check-submodules` no longer passes over in silence a guard that is not executable, one whose exec target points at another checkout, or a check script that is missing or not executable — each now gets its own row
