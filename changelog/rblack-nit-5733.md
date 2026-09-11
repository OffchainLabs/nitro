### Internal
- Clear the process-wide compiled-module cache after each Stylus native stack overflow test, so a cranelift retry in one test no longer leaves the next test running cranelift code that cannot overflow a 64KB stack.
- Report the temp-file error from `stackOverflowWatFile` to every caller, not just the first; the old form left every later test with an empty path.
