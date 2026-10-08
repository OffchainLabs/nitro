// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package externall1

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/params/forks"
)

func TestForkNameRoundTrips(t *testing.T) {
	for _, fork := range []forks.Fork{forks.Osaka, forks.Amsterdam} {
		got, ok := forkFromName(ForkName(fork))
		require.True(t, ok, ForkName(fork))
		require.Equal(t, fork, got)
	}
	_, ok := forkFromName("not-a-fork")
	require.False(t, ok)
}

func TestEveryPresetNamesAFork(t *testing.T) {
	for _, spec := range loadForkSpecs(t) {
		fork, ok := forkFromName(spec.Name)
		require.True(t, ok, spec.Name)
		require.Equal(t, spec.Name, forkSpecFor(t, fork).Name)
	}
}

func TestResolveForkDefaultsToFirstPreset(t *testing.T) {
	t.Setenv("NITRO_TEST_L1_FORK", "")
	require.Equal(t, loadForkSpecs(t)[0].Name, ForkName(ResolveFork(t)))
}

func TestGenesisConfigOverridesLetTheTestWin(t *testing.T) {
	zero, one := uint64(0), uint64(1)
	spec := forkSpec{ForkScheduleOverrides: map[string]*uint64{
		"bogotaTime":    nil,
		"amsterdamTime": &zero,
		"osakaTime":     &one,
	}}
	merged := genesisConfigOverrides(spec, map[string]interface{}{
		"amsterdamTime": uint64(30000),
		"osakaTime":     nil,
	})
	require.Equal(t, map[string]interface{}{
		"bogotaTime":    nil,
		"amsterdamTime": uint64(30000),
		"osakaTime":     nil,
	}, merged)
}

func TestLogTailKeepsTheNewestBytes(t *testing.T) {
	var b synchronizedBuffer
	_, _ = b.Write([]byte("old"))
	_, _ = b.Write([]byte(strings.Repeat("x", logTailBytes-3)))
	_, _ = b.Write([]byte("new"))
	tail := b.tail(logTailBytes)
	require.Equal(t, strings.Repeat("x", logTailBytes-3)+"new", tail)
	require.Equal(t, "new", b.tail(3))
}
