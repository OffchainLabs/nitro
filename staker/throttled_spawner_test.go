// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package staker

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"

	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/validator"
	"github.com/offchainlabs/nitro/validator/server_common"
)

type delayedSpawner struct {
	launchDelay time.Duration
}

func (s *delayedSpawner) Launch(_ *validator.ValidationInput, moduleRoot common.Hash) validator.ValidationRun {
	<-time.After(s.launchDelay)
	return server_common.NewValRun(containers.NewReadyPromise(validator.GoGlobalState{}, nil), moduleRoot)
}

func (s *delayedSpawner) WasmModuleRoots() ([]common.Hash, error) { return nil, nil }
func (s *delayedSpawner) Start(context.Context) error             { return nil }
func (s *delayedSpawner) Stop()                                   {}
func (s *delayedSpawner) Name() string                            { return "delayed" }
func (s *delayedSpawner) StylusArchs() []rawdb.WasmTarget         { return nil }
func (s *delayedSpawner) Capacity() int                           { return 4 }

func TestThrottledValidationSpawner(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	spawner := &delayedSpawner{}
	throttled := NewThrottledValidationSpawner(spawner)

	// Test initial state - should have full capacity
	if !throttled.Throttler.HasCapacity() {
		t.Fatal("should have capacity initially")
	}

	valInput := validator.ValidationInput{
		Id:                         0,
		HasDelayedMsg:              false,
		DelayedMsgNr:               0,
		Preimages:                  daprovider.PreimagesMap{},
		UserWasms:                  make(map[rawdb.WasmTarget]map[common.Hash][]byte),
		BatchInfo:                  []validator.BatchInfo{},
		DelayedMsg:                 []byte{},
		StartState:                 validator.GoGlobalState{},
		DebugChain:                 false,
		TargetParentChainBlockHash: common.Hash{},
		MelConfigAddress:           common.Address{},
	}

	// Launch 4 validations without delay - they complete immediately
	valRuns := make([]validator.ValidationRun, 0, 4)
	for i := 0; i < 4; i++ {
		if !throttled.Throttler.HasCapacity() {
			t.Fatal("should have capacity before launch", i)
		}
		throttled.Throttler.Acquire()
		valRun := throttled.Spawner.Launch(&valInput, common.Hash{})
		valRuns = append(valRuns, valRun)
	}

	// After acquiring 4, should have no capacity
	if throttled.Throttler.HasCapacity() {
		t.Fatal("should NOT have capacity after 4 acquires")
	}

	// Await and release
	for i := range valRuns {
		_, err := valRuns[i].Await(ctx)
		require.NoError(t, err)
		throttled.Throttler.Release()
	}

	// After releasing all, should have capacity again
	if !throttled.Throttler.HasCapacity() {
		t.Fatal("should have capacity after all releases")
	}

	// Test with delay - validations block so we can observe capacity changes
	spawner.launchDelay = time.Hour

	for i := 0; i < 4; i++ {
		if !throttled.Throttler.HasCapacity() {
			t.Fatal("should have capacity before delayed launch", i)
		}
		throttled.Throttler.Acquire()
		// Launch in goroutine since it blocks due to delay
		go throttled.Spawner.Launch(&valInput, common.Hash{})
	}

	// All 4 slots acquired - should have no capacity
	if throttled.Throttler.HasCapacity() {
		t.Fatal("should NOT have capacity after 4 acquires with delay")
	}

	// Release one and verify capacity returns
	throttled.Throttler.Release()
	if !throttled.Throttler.HasCapacity() {
		t.Fatal("should have capacity after one release")
	}

	// Release remaining 3
	for i := 0; i < 3; i++ {
		throttled.Throttler.Release()
	}

	// Should have full capacity again
	if !throttled.Throttler.HasCapacity() {
		t.Fatal("should have capacity after all releases")
	}
}
