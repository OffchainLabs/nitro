// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package testhelpers

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// Directory the dump is written to; the temp directory when unset.
const hangDumpDirVar = "NITRO_TEST_HANG_DUMP_DIR"

const maxDumpBytes = 64 << 20

// StartHangDump schedules a goroutine dump shortly before -test.timeout expires.
//
// Go's alarm dumps too, but nothing it prints has ever reached a CI sink
// (NIT-5758), so this runs first and writes to a file rather than to stderr.
func StartHangDump() {
	// -test.timeout holds its default until someone parses, and a caller that
	// forgets would leave the hang silent again rather than noisy.
	if !flag.Parsed() {
		flag.Parse()
	}
	timeout := testTimeout()
	if timeout <= 0 {
		return
	}
	lead := min(2*time.Minute, timeout/4)
	time.AfterFunc(timeout-lead, func() { writeHangDump(timeout, lead) })
}

func testTimeout() time.Duration {
	f := flag.Lookup("test.timeout")
	if f == nil {
		return 0
	}
	getter, ok := f.Value.(flag.Getter)
	if !ok {
		return 0
	}
	timeout, _ := getter.Get().(time.Duration)
	return timeout
}

func writeHangDump(timeout, lead time.Duration) {
	out, path, err := createDumpFile()
	if err != nil {
		fmt.Fprintf(os.Stderr, "hang dump: %v, writing to stderr instead\n", err)
		dumpGoroutines(os.Stderr, timeout, lead)
		return
	}
	defer out.Close()
	// Finish the file before stderr, which is the sink that goes missing.
	dumpGoroutines(out, timeout, lead)
	fmt.Fprintf(os.Stderr, "hang dump: %v left of the -test.timeout of %v, goroutine stacks written to %s\n", lead, timeout, path)
}

func createDumpFile() (*os.File, string, error) {
	dir := os.Getenv(hangDumpDirVar)
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, "", err
	}
	path := filepath.Join(dir, fmt.Sprintf("hang-dump-%s-%d.txt", filepath.Base(os.Args[0]), os.Getpid()))
	out, err := os.Create(path)
	return out, path, err
}

func dumpGoroutines(out io.Writer, timeout, lead time.Duration) {
	fmt.Fprintf(out, "goroutine dump taken %v before the -test.timeout of %v\n\n", lead, timeout)
	stacks, truncated := goroutineStacks()
	if _, err := out.Write(stacks); err != nil {
		fmt.Fprintf(os.Stderr, "hang dump: %v\n", err)
		return
	}
	if truncated {
		fmt.Fprintf(out, "\n[truncated at %d bytes]\n", len(stacks))
	}
}

// The same stacks pprof writes at debug level 2, which keep the wait durations
// that name a hung call. Unlike pprof, this reports the 64 MB cutoff.
func goroutineStacks() ([]byte, bool) {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return buf[:n], false
		}
		if len(buf) >= maxDumpBytes {
			return buf, true
		}
		buf = make([]byte, 2*len(buf))
	}
}
