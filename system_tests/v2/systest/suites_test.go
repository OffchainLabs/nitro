// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// External test package: blank-imports the test subpackages so their
// registrations run. Lives outside package systest to avoid an import cycle
// (systest can't import the suites).
package systest_test

import (
	"fmt"
	"os"
	"strings"
	"testing"

	_ "github.com/offchainlabs/nitro/system_tests/v2/arbos"
	_ "github.com/offchainlabs/nitro/system_tests/v2/batching"
	_ "github.com/offchainlabs/nitro/system_tests/v2/blocks"
	_ "github.com/offchainlabs/nitro/system_tests/v2/da"
	_ "github.com/offchainlabs/nitro/system_tests/v2/feed"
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

func TestSubpackagesAreImported(t *testing.T) {
	entries, err := os.ReadDir("../")
	if err != nil {
		t.Fatalf("read v2 dir: %v", err)
	}
	src, err := os.ReadFile("suites_test.go")
	if err != nil {
		t.Fatalf("read suites_test.go: %v", err)
	}
	suitesSrc := string(src)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "systest" || strings.HasPrefix(name, ".") {
			continue
		}
		want := fmt.Sprintf(`"github.com/offchainlabs/nitro/system_tests/v2/%s"`, name)
		if !strings.Contains(suitesSrc, want) {
			t.Errorf("subpackage %q not blank-imported in suites_test.go — add:\n\t_ %s", name, want)
		}
	}
}

func TestCIRunsEveryScenario(t *testing.T) {
	systest.CheckCICoverage(t, "../../../.github/workflows")
}
