// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// IDE entry points: one Test wrapper per scenario group.
package arbos

import (
	"testing"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func TestMain(m *testing.M) {
	systest.RunTestMain(m)
}

func TestOwnership(t *testing.T) { systest.RunScenarios(t, ownershipTests) }

func TestPrecompileMethods(t *testing.T) { systest.RunScenarios(t, precompileMethodTests) }

func TestPrecompileInclusion(t *testing.T) { systest.RunScenarios(t, precompileInclusionTests) }

func TestPrecompileSanity(t *testing.T) { systest.RunScenarios(t, precompileSanityTests) }

func TestPrecompileDoesntRevert(t *testing.T) {
	systest.RunScenarios(t, precompileDoesntRevertTests)
}

func TestNativeToken(t *testing.T) { systest.RunScenarios(t, nativeTokenTests) }

func TestAmsterdam(t *testing.T) { systest.RunScenarios(t, amsterdamTests) }
