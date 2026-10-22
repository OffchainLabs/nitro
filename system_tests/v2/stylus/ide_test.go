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

func TestCalls(t *testing.T) { systest.RunScenarios(t, callsTests) }

func TestFragmentLimits(t *testing.T) { systest.RunScenarios(t, fragmentLimitTests) }

func TestFragments(t *testing.T) { systest.RunScenarios(t, fragmentTests) }

func TestGasComparison(t *testing.T) { systest.RunScenarios(t, gasComparisonTests) }

func TestHostioTracer(t *testing.T) { systest.RunScenarios(t, hostioTracerTests) }

func TestInk(t *testing.T) { systest.RunScenarios(t, inkTests) }

func TestOpcodeTrace(t *testing.T) { systest.RunScenarios(t, opcodeTraceTests) }

func TestOpenPages(t *testing.T) { systest.RunScenarios(t, openPagesTests) }

func TestRPCActivation(t *testing.T) { systest.RunScenarios(t, rpcActivationTests) }

func TestStorageCacheLimit(t *testing.T) { systest.RunScenarios(t, storageCacheLimitTests) }

func TestStorageFlush(t *testing.T) { systest.RunScenarios(t, storageFlushTests) }

func TestStorageMemory(t *testing.T) { systest.RunScenarios(t, storageMemoryTests) }
