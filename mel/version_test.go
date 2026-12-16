// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package mel

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVersion_ZeroValue_IsVersionUnknown(t *testing.T) {
	var v Version
	require.Equal(t, VersionUnknown, v)
}

func TestVersion_String(t *testing.T) {
	require.Equal(t, "unknown", VersionUnknown.String())
	require.Equal(t, "pre-mel", PreMel.String())
	require.Equal(t, "mel0", Mel0.String())
	require.Equal(t, "mel1", Mel1.String())
	require.Equal(t, "unknown(99)", Version(99).String())
}

func TestVersionFromConfig_Known(t *testing.T) {
	for _, tc := range []struct {
		configVersion *big.Int
		want          Version
	}{
		{big.NewInt(0), Mel0},
		{big.NewInt(1), Mel1},
	} {
		t.Run(tc.configVersion.String(), func(t *testing.T) {
			got, err := VersionFromConfig(tc.configVersion)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestVersionFromConfig_Unknown(t *testing.T) {
	for _, configVersion := range []*big.Int{
		big.NewInt(2),
		big.NewInt(-1),
		new(big.Int).Lsh(big.NewInt(1), 64),
		nil,
	} {
		t.Run(configVersion.String(), func(t *testing.T) {
			got, err := VersionFromConfig(configVersion)
			require.ErrorIs(t, err, ErrUnknownMelVersion)
			require.Equal(t, VersionUnknown, got)
		})
	}
}
