// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// IDE entry points: one Test wrapper per scenario group.
package staking

import (
	"testing"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func TestMain(m *testing.M) {
	systest.RunTestMain(m)
}

func TestWithdrawal(t *testing.T)  { systest.RunScenarios(t, withdrawalTests) }
func TestFastConfirm(t *testing.T) { systest.RunScenarios(t, fastConfirmTests) }
