// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// IDE entry points: one Test wrapper per scenario group.
package batching

import (
	"testing"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func TestMain(m *testing.M) {
	systest.RunTestMain(m)
}

func TestBatchPoster(t *testing.T) { systest.RunScenarios(t, batchPosterTests) }

func TestBatchSizeLimit(t *testing.T) { systest.RunScenarios(t, batchSizeLimitTests) }

func TestLargeTx(t *testing.T) { systest.RunScenarios(t, largeTxTests) }

func TestDelayBuffer(t *testing.T) { systest.RunScenarios(t, delayBufferTests) }

func TestFirstBatchMismatch(t *testing.T) { systest.RunScenarios(t, firstBatchMismatchTests) }
