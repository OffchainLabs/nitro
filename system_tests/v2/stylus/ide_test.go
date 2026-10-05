// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// IDE entry points: one Test wrapper per scenario group.
package stylus

import (
	"testing"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func TestMain(m *testing.M) {
	systest.RunTestMain(m)
}

func TestActivation(t *testing.T) { systest.RunScenarios(t, activationTests) }

func TestActivationGas(t *testing.T) { systest.RunScenarios(t, activationGasTests) }

func TestCallDepth(t *testing.T) { systest.RunScenarios(t, callDepthTests) }

func TestOpenPages(t *testing.T) { systest.RunScenarios(t, openPagesTests) }

func TestRPCActivation(t *testing.T) { systest.RunScenarios(t, rpcActivationTests) }

func TestStorageCacheLimit(t *testing.T) { systest.RunScenarios(t, storageCacheLimitTests) }

func TestStorageMemory(t *testing.T) { systest.RunScenarios(t, storageMemoryTests) }
