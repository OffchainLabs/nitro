// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package mel

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/solgen/go/mel0/rollupgen"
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
	caller.results[rollupCall(t, "melConfig")] = addressOut(common.Address{})
	_, err := ReadConfig(context.Background(), rollupAddr, caller)
	require.ErrorIs(t, err, ErrMelConfigUnset)
}

func TestReadConfig_BridgeMismatch(t *testing.T) {
	caller := melChain(t, 0)
	caller.results[melConfigCall(t, "bridge")] = addressOut(common.HexToAddress("0x4"))
	_, err := ReadConfig(context.Background(), rollupAddr, caller)
	require.ErrorIs(t, err, ErrMelConfigBridgeMismatch)
}

func TestReadConfig_TransientError(t *testing.T) {
	transient := errors.New("connection refused")
	for _, tc := range []struct {
		name   string
		failed call
	}{
		{"rollup.melConfig", rollupCall(t, "melConfig")},
		{"melConfig.version", melConfigCall(t, "version")},
		{"melConfig.bridge", melConfigCall(t, "bridge")},
		{"rollup.bridge", rollupCall(t, "bridge")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := melChain(t, 0)
			caller.results[tc.failed] = failing(transient)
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
	rollupAddr    = common.HexToAddress("0x1")
	melConfigAddr = common.HexToAddress("0x2")
	bridgeAddr    = common.HexToAddress("0x3")
)

type call struct {
	to       common.Address
	selector [4]byte
}

type result struct {
	out []byte
	err error
}

// fakeCaller answers eth_calls by callee and selector and fails the test on
// any call it was not given, so a test also proves which calls are not made.
type fakeCaller struct {
	t       *testing.T
	results map[call]result
}

func (c *fakeCaller) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	// A one-byte placeholder: the bindings only check that code is non-empty, and
	// only when a call returns no data
	return []byte{0x60}, nil
}

func (c *fakeCaller) CallContract(_ context.Context, msg ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	require.NotNil(c.t, msg.To)
	require.Len(c.t, msg.Data, 4)
	r, ok := c.results[call{to: *msg.To, selector: [4]byte(msg.Data)}]
	require.True(c.t, ok, "unexpected call to %v with selector %x", msg.To, msg.Data)
	return r.out, r.err
}

func selector(t *testing.T, md *bind.MetaData, method string) [4]byte {
	parsed, err := md.GetAbi()
	require.NoError(t, err)
	m, ok := parsed.Methods[method]
	require.True(t, ok, method)
	return [4]byte(m.ID)
}

func rollupCall(t *testing.T, method string) call {
	return call{to: rollupAddr, selector: selector(t, rollupgen.RollupUserLogicMetaData, method)}
}

func melConfigCall(t *testing.T, method string) call {
	return call{to: melConfigAddr, selector: selector(t, rollupgen.MelConfigMetaData, method)}
}

func addressOut(a common.Address) result {
	return result{out: common.LeftPadBytes(a.Bytes(), 32)}
}

func uintOut(v uint64) result {
	return result{out: common.LeftPadBytes(new(big.Int).SetUint64(v).Bytes(), 32)}
}

func failing(err error) result {
	return result{err: err}
}

// melChain is a MEL rollup whose MelConfig reports version and the rollup's
// own bridge.
func melChain(t *testing.T, version uint64) *fakeCaller {
	return &fakeCaller{t: t, results: map[call]result{
		rollupCall(t, "melConfig"):  addressOut(melConfigAddr),
		rollupCall(t, "bridge"):     addressOut(bridgeAddr),
		melConfigCall(t, "version"): uintOut(version),
		melConfigCall(t, "bridge"):  addressOut(bridgeAddr),
	}}
}

// preMelChain is a rollup whose logic has no melConfig(); it has no MelConfig
// entries, so any call there fails the test.
func preMelChain(t *testing.T) *fakeCaller {
	return &fakeCaller{t: t, results: map[call]result{
		rollupCall(t, "melConfig"): failing(errors.New("execution reverted")),
	}}
}
