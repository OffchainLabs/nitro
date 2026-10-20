// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"testing"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func TestMain(m *testing.M) {
	systest.RunTestMain(m)
}

func TestNonces(t *testing.T) { systest.RunScenarios(t, nonceTests) }

func TestPGAOrdering(t *testing.T) { systest.RunScenarios(t, pgaOrderingTests) }

func TestPGAHandling(t *testing.T) { systest.RunScenarios(t, pgaHandlingTests) }

func TestSizeSampling(t *testing.T) { systest.RunScenarios(t, sizeSamplingTests) }

func TestExecutionClientOnly(t *testing.T) { systest.RunScenarios(t, executionClientOnlyTests) }

func TestForwarder(t *testing.T) { systest.RunScenarios(t, forwarderTests) }

func TestForwardSync(t *testing.T) { systest.RunScenarios(t, forwardSyncTests) }

func TestBlockPace(t *testing.T) { systest.RunScenarios(t, blockPaceTests) }

func TestMaintenance(t *testing.T) { systest.RunScenarios(t, maintenanceTests) }

func TestTransactionFeed(t *testing.T) { systest.RunScenarios(t, transactionFeedTests) }

func TestCoordinator(t *testing.T) { systest.RunScenarios(t, coordinatorTests) }
