// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package externall1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/params/forks"
	"github.com/ethereum/go-ethereum/rpc"
)

// forkSpec mirrors one entry of l1-forks.json, the single source for the
// tested fork presets. The file is an ordered list; its first entry is the
// default preset. The geth pin is also read by the Makefile and the nightly
// pin-freshness check; the harness uses the fork schedule the pinned geth's
// developer genesis is expected to carry and the fork-time overrides to apply
// on top of it.
type forkSpec struct {
	Name                    string   `json:"name"`
	GethPin                 string   `json:"gethPin"`
	ExpectedDevForkSchedule []string `json:"expectedDevForkSchedule"`
	// ForkScheduleOverrides maps fork names to their activation times.
	// A JSON null deletes the corresponding developer-genesis config key.
	ForkScheduleOverrides map[string]*uint64 `json:"forkScheduleOverrides"`
}

// repoRoot locates the repository from this file's path, so the presets and
// pinned binaries resolve from any package's test directory.
func repoRoot() string {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		panic("could not locate the repository root; run make build-upstream-geth and set NITRO_TEST_L1_GETH")
	}
	return filepath.Join(filepath.Dir(filename), "..", "..", "..")
}

// ResolveFork returns ForkFromEnv's preset, failing the test on its error.
func ResolveFork(t testing.TB) forks.Fork {
	t.Helper()
	fork, err := ForkFromEnv()
	require.NoError(t, err)
	return fork
}

// ForkFromEnv returns the preset NITRO_TEST_L1_FORK names, or the first entry
// of l1-forks.json when it is empty. It is the only place the string becomes a
// typed forks.Fork; everything downstream compares the typed constants.
func ForkFromEnv() (forks.Fork, error) {
	specs, err := readForkSpecs()
	if err != nil {
		return 0, err
	}
	name := os.Getenv("NITRO_TEST_L1_FORK")
	if name == "" {
		name = specs[0].Name
	}
	names := make([]string, 0, len(specs))
	known := false
	for _, spec := range specs {
		names = append(names, spec.Name)
		known = known || spec.Name == name
	}
	if !known {
		return 0, fmt.Errorf("unknown NITRO_TEST_L1_FORK value %q: expected one of %s (from l1-forks.json)", name, strings.Join(names, ", "))
	}
	fork, ok := forkFromName(name)
	if !ok {
		return 0, fmt.Errorf("l1-forks.json preset %q does not match any go-ethereum fork constant", name)
	}
	return fork, nil
}

// ForkName is the lowercase preset name used at the string boundaries: the
// l1-<name> binary directory, the l1-fork= log label, and the CI matrix
// values.
func ForkName(fork forks.Fork) string {
	return strings.ToLower(fork.String())
}

// forkFromName maps a preset name back to geth's typed fork constant. It
// scans the constants from Frontier upward until geth stops recognizing the
// value, so no fork is named here.
func forkFromName(name string) (forks.Fork, bool) {
	unknown := forks.Fork(-1).String()
	for f := forks.Frontier; f.String() != unknown; f++ {
		if ForkName(f) == name {
			return f, true
		}
	}
	return 0, false
}

// loadForkSpecs reads l1-forks.json, failing on an empty list or a missing or
// repeated name.
func loadForkSpecs(t testing.TB) []forkSpec {
	t.Helper()
	specs, err := readForkSpecs()
	require.NoError(t, err)
	return specs
}

func readForkSpecs() ([]forkSpec, error) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "l1-forks.json"))
	if err != nil {
		return nil, fmt.Errorf("reading l1-forks.json: %w", err)
	}
	var specs []forkSpec
	if err := json.Unmarshal(data, &specs); err != nil {
		return nil, fmt.Errorf("l1-forks.json must be a list of fork presets: %w", err)
	}
	if len(specs) == 0 {
		return nil, errors.New("l1-forks.json defines no fork presets")
	}
	seen := make(map[string]struct{}, len(specs))
	for i, spec := range specs {
		if spec.Name == "" {
			return nil, fmt.Errorf("l1-forks.json entry %d has an empty name", i)
		}
		if _, dup := seen[spec.Name]; dup {
			return nil, fmt.Errorf("l1-forks.json has more than one entry named %q", spec.Name)
		}
		seen[spec.Name] = struct{}{}
	}
	return specs, nil
}

// forkSpecFor returns the l1-forks.json entry for fork.
func forkSpecFor(t testing.TB, fork forks.Fork) forkSpec {
	t.Helper()
	name := ForkName(fork)
	for _, spec := range loadForkSpecs(t) {
		if spec.Name == name {
			return spec
		}
	}
	t.Fatalf("l1-forks.json has no entry named %q", name)
	panic("unreachable")
}

// pinnedGethBinary returns the pinned geth binary for the fork preset, one pin
// per l1-forks.json entry (see build-upstream-geth in the Makefile).
func pinnedGethBinary(fork forks.Fork) string {
	return filepath.Join(repoRoot(), "target", "bin", "l1-"+ForkName(fork), "geth")
}

// VerifyHeader checks that the latest L1 header round-trips from JSON to the
// typed header with the same hash, and that from Amsterdam on it carries the
// blockAccessListHash and slotNumber fields.
func VerifyHeader(t testing.TB, ctx context.Context, rpcClient rpc.ClientInterface, fork forks.Fork) {
	t.Helper()
	var block map[string]json.RawMessage
	if err := rpcClient.CallContext(ctx, &block, "eth_getBlockByNumber", "latest", false); err != nil {
		t.Fatalf("eth_getBlockByNumber: %v", err)
	}
	if fork >= forks.Amsterdam {
		for _, field := range []string{"blockAccessListHash", "slotNumber"} {
			value, ok := block[field]
			if !ok || len(value) == 0 || strings.TrimSpace(string(value)) == "null" {
				t.Fatalf("External L1 latest block does not contain a non-null %s field", field)
			}
		}
	}
	var rpcHash common.Hash
	if err := json.Unmarshal(block["hash"], &rpcHash); err != nil {
		t.Fatalf("decoding block hash: %v", err)
	}
	header, err := ethclient.NewClient(rpcClient).HeaderByHash(ctx, rpcHash)
	if err != nil {
		t.Fatalf("HeaderByHash: %v", err)
	}
	if fork >= forks.Amsterdam && header.BlockAccessListHash == nil {
		t.Fatal("Typed external L1 header does not contain blockAccessListHash")
	}
	if header.Hash() != rpcHash {
		t.Fatalf("Typed external L1 header hash mismatch: got %s, want %s", header.Hash(), rpcHash)
	}
	if fork >= forks.Amsterdam {
		t.Log("Verified Amsterdam blockAccessListHash and slotNumber fields on the external L1")
	}
}
