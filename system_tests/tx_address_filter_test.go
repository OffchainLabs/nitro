// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
)

func storeFilterHashes(t *testing.T, store *addressfilter.HashStore, id uuid.UUID, salt uuid.UUID, scheme addressfilter.HashingScheme, hashes []common.Hash, digest string) {
	t.Helper()
	require.NoError(t, store.Store(digest, len(hashes), func(addHash func(common.Hash)) (*addressfilter.ListMeta, error) {
		for _, h := range hashes {
			addHash(h)
		}
		return &addressfilter.ListMeta{ID: id, Salt: salt, Scheme: scheme}, nil
	}))
}

func isFilteredError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "Transaction rejected by chain policy")
}

func deployAddressFilterTestContract(t *testing.T, ctx context.Context, builder *NodeBuilder) (common.Address, *localgen.AddressFilterTest) {
	t.Helper()
	auth := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	addr, tx, contract, err := localgen.DeployAddressFilterTest(&auth, builder.L2.Client)
	Require(t, err, "could not deploy AddressFilterTest contract")
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
	return addr, contract
}

func TestFilteringReadyWithoutAddressFilter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false)
	builder.isSequencer = true
	cleanup := builder.Build(t)
	defer cleanup()

	if !builder.L2.ExecNode.Sequencer.FilteringReady() {
		t.Fatal("FilteringReady should be true when no address filter service is configured")
	}
}

func TestGenerateAddressHashesFixtureScript(t *testing.T) {
	const script = "../scripts/generate-address-hashes-fixture.sh"
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available; skipping generator script test")
	}
	salt := uuid.MustParse("ce823987-8c5b-42c8-9d44-11df313b91e9")
	addrs := []common.Address{
		common.HexToAddress("0xddfabcdc4d8ffc6d5beaf154f18b778f892a0740"), // vendor vector
		common.HexToAddress("0x0000000000000000000000000000000000000000"), // all-zero
		common.HexToAddress("0xffffffffffffffffffffffffffffffffffffffff"), // all-ff
	}
	addrStrs := make([]string, len(addrs))
	for i, a := range addrs {
		addrStrs[i] = a.Hex()
	}
	csv := strings.Join(addrStrs, ",")

	for _, scheme := range []addressfilter.HashingScheme{
		addressfilter.HashingSchemeStringInput,
		addressfilter.HashingSchemeRawBytesInput,
		addressfilter.HashingSchemePlaintext,
	} {
		t.Run(string(scheme), func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "list.json")
			cmd := exec.Command("bash", script, // #nosec G204 -- test-only, all args are in-test constants
				"--hashing-scheme", string(scheme),
				"--salt", salt.String(),
				"--addresses", csv,
				"--size", "1MB", "--out", out)
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("generator failed: %v\n%s", err, b)
			}

			var payload struct {
				Salt          string   `json:"salt"`
				HashingScheme string   `json:"hashing_scheme"`
				Hashes        []string `json:"hashes"`
			}
			data, err := os.ReadFile(out)
			Require(t, err)
			Require(t, json.Unmarshal(data, &payload))
			if payload.HashingScheme != string(scheme) {
				t.Fatalf("hashing_scheme: got %q want %q", payload.HashingScheme, scheme)
			}

			hashes := make([]common.Hash, len(payload.Hashes))
			set := make(map[common.Hash]struct{}, len(payload.Hashes))
			for i, h := range payload.Hashes {
				hashes[i] = common.HexToHash(h)
				set[hashes[i]] = struct{}{}
			}

			// Each address's production-computed hash must appear in the generated file.
			prefix := addressfilter.GetHashStringInputPrefix(salt)
			for _, a := range addrs {
				var want common.Hash
				switch scheme {
				case addressfilter.HashingSchemeRawBytesInput:
					want = addressfilter.HashRawBytesInput(salt, a)
				case addressfilter.HashingSchemePlaintext:
					want = common.BytesToHash(a.Bytes())
				default:
					want = addressfilter.HashStringInputWithPrefix(prefix, a)
				}
				if _, ok := set[want]; !ok {
					t.Fatalf("addr %s: production hash %s missing from generated file", a.Hex(), want.Hex())
				}
			}

			// The generated file loads and filters via the production HashStore.
			store := addressfilter.NewHashStore(100)
			storeFilterHashes(t, store, uuid.New(), salt, scheme, hashes, "test")
			for _, a := range addrs {
				if restricted, _ := store.IsRestricted(a); !restricted {
					t.Fatalf("addr %s should be restricted under %s", a.Hex(), scheme)
				}
			}
			if restricted, _ := store.IsRestricted(common.HexToAddress("0x00000000000000000000000000000000cafef00d")); restricted {
				t.Fatal("unlisted address must not be restricted")
			}
		})
	}
}
