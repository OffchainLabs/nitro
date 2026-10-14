// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// IDE entry points: one Test wrapper per scenario group.
package smoketest

import (
	"testing"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func TestMain(m *testing.M) {
	systest.RunTestMain(m)
}

func TestTransfers(t *testing.T) { systest.RunScenarios(t, transferTests) }

func TestDeployment(t *testing.T) { systest.RunScenarios(t, deploymentTests) }

func TestP256Verify(t *testing.T) { systest.RunScenarios(t, p256VerifyTests) }

func TestMultiNode(t *testing.T) { systest.RunScenarios(t, multiNodeTests) }

func TestRestart(t *testing.T) { systest.RunScenarios(t, restartTests) }

func TestRetryables(t *testing.T) { systest.RunScenarios(t, retryableTests) }

func TestRollupDeploy(t *testing.T) { systest.RunScenarios(t, rollupDeployTests) }
