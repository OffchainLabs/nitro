### Fixed
- Stop background database workers before closing databases when node startup fails, preventing a crash (and freezer corruption on restart loops) that masked the real startup error.
