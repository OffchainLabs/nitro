// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//go:build !wasm

package programs

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// tryActivate drives the guard at the top of activateProgram. The wasm is
// deliberately invalid: a request the guard rejects returns before reading it,
// and one it admits fails later for an unrelated reason, which is all these
// tests distinguish.
func tryActivate(t *testing.T, cfg *StylusTargetConfig, runCtx *core.MessageRunContext) error {
	t.Helper()
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)
	if cfg != nil {
		statedb.Database().CodeDB().SetArbNodeConfig(cfg)
	}
	_, err = activateProgram(
		statedb, common.Address{1}, common.Hash{2}, []byte{0},
		1, 1, params.ArbosVersion_Stylus, false,
		newTestBurner(30_000_000), runCtx,
	)
	return err
}

func TestActivationRejectedOffChainByDefault(t *testing.T) {
	for _, tc := range []struct {
		name   string
		runCtx *core.MessageRunContext
	}{
		{"gas estimation", core.NewMessageGasEstimationContext()},
		{"ethcall", core.NewMessageEthcallContext()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// nil config means the node published none, so the defaults apply.
			require.ErrorIs(t, tryActivate(t, nil, tc.runCtx), ErrOffchainActivationNotAllowed)
			require.ErrorIs(t, tryActivate(t, &StylusTargetConfig{AllowOffchainActivation: false}, tc.runCtx), ErrOffchainActivationNotAllowed)
		})
	}
}

func TestActivationAllowedOffChainWhenConfigured(t *testing.T) {
	for _, tc := range []struct {
		name   string
		runCtx *core.MessageRunContext
	}{
		{"gas estimation", core.NewMessageGasEstimationContext()},
		{"ethcall", core.NewMessageEthcallContext()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tryActivate(t, &StylusTargetConfig{AllowOffchainActivation: true}, tc.runCtx)
			require.NotErrorIs(t, err, ErrOffchainActivationNotAllowed)
		})
	}
}

// TestActivationNeverRejectedOnChain covers the property that keeps this node
// setting off consensus: onchain execution activates whatever the flag says.
func TestActivationNeverRejectedOnChain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		runCtx *core.MessageRunContext
	}{
		{"commit", core.NewMessageCommitContext(nil)},
		{"sequencing", core.NewMessageSequencingContext(nil)},
		{"delayed sequencing", core.NewMessageDelayedSequencingContext(nil)},
		{"replay", core.NewMessageReplayContext()},
		{"recording", core.NewMessageRecordingContext(nil)},
		{"prefetch", core.NewMessagePrefetchContext()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tryActivate(t, &StylusTargetConfig{AllowOffchainActivation: false}, tc.runCtx)
			require.NotErrorIs(t, err, ErrOffchainActivationNotAllowed)
		})
	}
}
