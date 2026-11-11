// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package protocol

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestContractGeneration_ZeroValue_IsV3_2_0(t *testing.T) {
	var gen ContractGeneration
	require.Equal(t, ContractGenerationV3_2_0, gen)
}

func TestContractGeneration_String(t *testing.T) {
	require.Equal(t, "v3_2_0", ContractGenerationV3_2_0.String())
	require.Equal(t, "mel0", ContractGenerationMel0.String())
	require.Equal(t, "unknown(99)", ContractGeneration(99).String())
}
