// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package protocol

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/offchainlabs/nitro/mel"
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

func TestContractGeneration_MelVersion_Known(t *testing.T) {
	for _, tc := range []struct {
		gen  ContractGeneration
		want mel.Version
	}{
		{ContractGenerationV3_2_0, mel.PreMel},
		{ContractGenerationMel0, mel.Mel0},
	} {
		t.Run(tc.gen.String(), func(t *testing.T) {
			got, err := tc.gen.MelVersion()
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestContractGeneration_MelVersion_Unknown(t *testing.T) {
	got, err := ContractGeneration(99).MelVersion()
	require.ErrorIs(t, err, ErrUnsupportedContractGeneration)
	require.ErrorContains(t, err, "unknown(99)")
	require.Equal(t, mel.VersionUnknown, got)
}
