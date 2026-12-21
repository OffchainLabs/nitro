// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package mel

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/solgen/go/mel0/rollupgen"
	"github.com/offchainlabs/nitro/util/testhelpers/fakecontract"
)

func TestReadConfig_PreMel(t *testing.T) {
	cfg, err := ReadConfig(context.Background(), rollupAddr, preMelChain(t))
	require.NoError(t, err)
	require.Equal(t, Config{Version: PreMel}, cfg)
}

func TestReadConfig_Versions_Known(t *testing.T) {
	for _, tc := range []struct {
		configVersion uint64
		want          Version
	}{
		{0, Mel0},
		{1, Mel1},
	} {
		t.Run(tc.want.String(), func(t *testing.T) {
			cfg, err := ReadConfig(context.Background(), rollupAddr, melChain(t, tc.configVersion))
			require.NoError(t, err)
			require.Equal(t, Config{Version: tc.want, Address: melConfigAddr, Bridge: bridgeAddr}, cfg)
		})
	}
}

func TestReadConfig_Versions_Unknown(t *testing.T) {
	_, err := ReadConfig(context.Background(), rollupAddr, melChain(t, 2))
	require.ErrorIs(t, err, ErrUnknownMelVersion)
}

func TestReadConfig_MelConfigUnset(t *testing.T) {
	caller := melChain(t, 0)
	caller.Answer(rollupAddr, rollupgen.RollupUserLogicMetaData, "melConfig", common.Address{})
	_, err := ReadConfig(context.Background(), rollupAddr, caller)
	require.ErrorIs(t, err, ErrMelConfigUnset)
}

func TestReadConfig_BridgeMismatch(t *testing.T) {
	caller := melChain(t, 0)
	caller.Answer(melConfigAddr, rollupgen.MelConfigMetaData, "bridge", otherBridgeAddr)
	_, err := ReadConfig(context.Background(), rollupAddr, caller)
	require.ErrorIs(t, err, ErrMelConfigBridgeMismatch)
}

func TestReadConfig_TransientError(t *testing.T) {
	transient := errors.New("connection refused")
	for _, tc := range []struct {
		name     string
		contract common.Address
		meta     *bind.MetaData
		method   string
	}{
		{"rollup.melConfig", rollupAddr, rollupgen.RollupUserLogicMetaData, "melConfig"},
		{"melConfig.version", melConfigAddr, rollupgen.MelConfigMetaData, "version"},
		{"melConfig.bridge", melConfigAddr, rollupgen.MelConfigMetaData, "bridge"},
		{"rollup.bridge", rollupAddr, rollupgen.RollupUserLogicMetaData, "bridge"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := melChain(t, 0)
			caller.Fail(tc.contract, tc.meta, tc.method, transient)
			_, err := ReadConfig(context.Background(), rollupAddr, caller)
			require.ErrorIs(t, err, transient)
			for _, sentinel := range []error{ErrMelConfigUnset, ErrMelConfigBridgeMismatch, ErrUnknownMelVersion, ErrUnsupportedMelVersion} {
				require.NotErrorIs(t, err, sentinel)
			}
		})
	}
}

func TestCheckSupported_AcceptsPreMelAndMel0(t *testing.T) {
	require.NoError(t, CheckSupported(Config{Version: PreMel}))
	require.NoError(t, CheckSupported(Config{Version: Mel0, Address: melConfigAddr, Bridge: bridgeAddr}))
}

func TestCheckSupported_RejectsVersionUnknown(t *testing.T) {
	err := CheckSupported(Config{})
	require.ErrorIs(t, err, ErrUnsupportedMelVersion)
	require.ErrorContains(t, err, "unknown")
}

func TestCheckSupported_RejectsMel1(t *testing.T) {
	err := CheckSupported(Config{Version: Mel1, Address: melConfigAddr, Bridge: bridgeAddr})
	require.ErrorIs(t, err, ErrUnsupportedMelVersion)
	require.ErrorContains(t, err, "mel1")
}

// Test fixtures

var (
	rollupAddr      = common.HexToAddress("0x1")
	melConfigAddr   = common.HexToAddress("0x2")
	bridgeAddr      = common.HexToAddress("0x3")
	otherBridgeAddr = common.HexToAddress("0x4")
)

// melChain is a MEL rollup whose MelConfig reports version and the rollup's
// own bridge.
func melChain(t *testing.T, version uint64) *fakecontract.Caller {
	t.Helper()
	caller := fakecontract.NewCaller(t)
	caller.Answer(rollupAddr, rollupgen.RollupUserLogicMetaData, "melConfig", melConfigAddr)
	caller.Answer(rollupAddr, rollupgen.RollupUserLogicMetaData, "bridge", bridgeAddr)
	caller.Answer(melConfigAddr, rollupgen.MelConfigMetaData, "version", new(big.Int).SetUint64(version))
	caller.Answer(melConfigAddr, rollupgen.MelConfigMetaData, "bridge", bridgeAddr)
	return caller
}

// preMelChain is a rollup whose logic has no melConfig(); it has no MelConfig
// entries, so any call there fails the test.
func preMelChain(t *testing.T) *fakecontract.Caller {
	t.Helper()
	caller := fakecontract.NewCaller(t)
	caller.Fail(rollupAddr, rollupgen.RollupUserLogicMetaData, "melConfig", errors.New("execution reverted"))
	return caller
}
