// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//go:build systest

// External test package: blank-imports the test subpackages so their
// registrations run, then hands off to systest.Run. Lives outside
// package systest to avoid an import cycle (systest can't import the suites).
package systest_test

import (
	"fmt"
	"os"
	"strings"
	"testing"

	_ "github.com/offchainlabs/nitro/system_tests/v2/arbos"
	_ "github.com/offchainlabs/nitro/system_tests/v2/batching"
	_ "github.com/offchainlabs/nitro/system_tests/v2/blocks"
	_ "github.com/offchainlabs/nitro/system_tests/v2/filtering"
	_ "github.com/offchainlabs/nitro/system_tests/v2/gas"
	_ "github.com/offchainlabs/nitro/system_tests/v2/genesis"
	_ "github.com/offchainlabs/nitro/system_tests/v2/l3"
	_ "github.com/offchainlabs/nitro/system_tests/v2/messaging"
	_ "github.com/offchainlabs/nitro/system_tests/v2/rpc"
	_ "github.com/offchainlabs/nitro/system_tests/v2/sequencer"
	_ "github.com/offchainlabs/nitro/system_tests/v2/smoketest"
	_ "github.com/offchainlabs/nitro/system_tests/v2/staking"
	_ "github.com/offchainlabs/nitro/system_tests/v2/stylus"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	_ "github.com/offchainlabs/nitro/system_tests/v2/validation"
)

func TestMain(m *testing.M) {
	systest.RunTestMain(m)
}

func TestRunner(t *testing.T) {
	systest.Run(t)
}

func TestSubpackagesAreImported(t *testing.T) {
	entries, err := os.ReadDir("../")
	if err != nil {
		t.Fatalf("read v2 dir: %v", err)
	}
	src, err := os.ReadFile("runner_test.go")
	if err != nil {
		t.Fatalf("read runner_test.go: %v", err)
	}
	runnerSrc := string(src)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "systest" || strings.HasPrefix(name, ".") {
			continue
		}
		want := fmt.Sprintf(`"github.com/offchainlabs/nitro/system_tests/v2/%s"`, name)
		if !strings.Contains(runnerSrc, want) {
			t.Errorf("subpackage %q not blank-imported in runner_test.go — add:\n\t_ %s", name, want)
		}
	}
}
