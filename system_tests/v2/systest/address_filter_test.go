// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"bytes"
	"context"
	"testing"

	"github.com/johannesboyne/gofakes3"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/util/containers"
)

func TestAddressFilterReachesOnlyItsNode(t *testing.T) {
	e := newEnv(t, context.Background(), Spec{})
	plain, plainFilter := configureSequencer(t, e, Spec{}, overrides{}, arbnode.ConfigDefaultL2Test(), nil)
	if plainFilter != nil || plain.Exec.TransactionFiltering.Enable {
		t.Fatal("a node without AddressFilter got a filter")
	}
	filtering, filter := configureSequencer(t, e, Spec{}, overrides{Sequencer: nodeSpec{addressFilter: true}}, arbnode.ConfigDefaultL2Test(), nil)
	if filter == nil || !filtering.Exec.TransactionFiltering.Enable {
		t.Fatal("a node with AddressFilter got no filter")
	}
}

func TestNewAddressFilter(t *testing.T) {
	execCfg := defaultExecConfig(t, containers.None[StateScheme]())
	backend := newAddressFilter(t, execCfg)
	if backend == nil {
		t.Fatal("AddressFilter: want a backend, got nil")
	}
	filtering := execCfg.TransactionFiltering
	if !filtering.Enable {
		t.Error("TransactionFiltering.Enable not set")
	}
	if url := filtering.TransactionFiltererRPCClient.URL; url != gethexec.TransactionFiltererURLNone {
		t.Errorf("TransactionFiltererRPCClient.URL = %q, want %q", url, gethexec.TransactionFiltererURLNone)
	}
	if n := len(filtering.AddressFilter.Files); n != 1 {
		t.Fatalf("AddressFilter.Files = %d, want 1", n)
	}

	service, err := addressfilter.NewFilterService(&filtering.AddressFilter)
	if err != nil {
		t.Fatalf("NewFilterService: %v", err)
	}
	if err := service.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if n := service.GetHashStore(t, 0).Size(); n != 0 {
		t.Fatalf("initial list size = %d, want 0", n)
	}

	filtered := common.HexToAddress("0x1")
	body, err := hashListJSON([]common.Address{filtered})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.PutObject(addressFilterBucket, addressFilterObjectKey, map[string]string{},
		bytes.NewReader(body), int64(len(body)), &gofakes3.PutConditions{}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if err := service.TriggerSyncForTest(t, t.Context()); err != nil {
		t.Fatalf("TriggerSyncForTest: %v", err)
	}
	store := service.GetHashStore(t, 0)
	if restricted, _ := store.IsRestricted(filtered); !restricted {
		t.Errorf("%v not restricted after sync", filtered)
	}
	if restricted, _ := store.IsRestricted(common.HexToAddress("0x2")); restricted {
		t.Error("unlisted address restricted")
	}
}
