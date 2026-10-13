// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// IDE entry points: one Test wrapper per scenario group.
package messaging

import (
	"testing"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func TestMain(m *testing.M) {
	systest.RunTestMain(m)
}

func TestDelayedInbox(t *testing.T)        { systest.RunScenarios(t, delayedInboxTests) }
func TestRetryables(t *testing.T)          { systest.RunScenarios(t, retryableTests) }
func TestRetryableFees(t *testing.T)       { systest.RunScenarios(t, retryableFeeTests) }
func TestDelayedTxs(t *testing.T)          { systest.RunScenarios(t, delayedTxTests) }
func TestAmsterdamTransition(t *testing.T) { systest.RunScenarios(t, amsterdamTransitionTests) }
