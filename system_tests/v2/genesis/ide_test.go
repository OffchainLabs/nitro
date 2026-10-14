// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package genesis

import (
	"testing"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func TestMain(m *testing.M) {
	systest.RunTestMain(m)
}

func TestGenesisContractState(t *testing.T) { systest.RunScenarios(t, contractStateTests) }

func TestGenesisAssertion(t *testing.T) { systest.RunScenarios(t, genesisAssertionTests) }
