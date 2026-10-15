// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package testhelpers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteGoroutineDumpWritesDistinctFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(hangDumpDirVar, dir)
	stacks, first, err := WriteGoroutineDump("first")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stacks), "TestWriteGoroutineDumpWritesDistinctFiles") {
		t.Errorf("returned stacks miss the calling goroutine")
	}
	_, second, err := WriteGoroutineDump("second")
	if err != nil {
		t.Fatal(err)
	}
	if first == second || filepath.Dir(first) != dir || filepath.Dir(second) != dir {
		t.Fatalf("want two files in %s, got %s and %s", dir, first, second)
	}
	content, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(content), "first\n\n") || !strings.Contains(string(content), "goroutine ") {
		t.Errorf("dump lacks its header or stacks:\n%.200s", content)
	}
}
