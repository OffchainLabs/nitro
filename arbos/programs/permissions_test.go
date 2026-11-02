// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/offchainlabs/nitro/blob/master/LICENSE.md

package programs

import (
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	gethParams "github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/storage"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

func newPermissionsTestPrograms(t *testing.T) *Programs {
	t.Helper()
	sto := storage.NewMemoryBacked(burn.NewSystemBurner(nil, false))
	Initialize(gethParams.ArbosVersion_70, sto)
	return Open(gethParams.ArbosVersion_70, sto)
}

func TestActivationPermitted(t *testing.T) {
	programs := newPermissionsTestPrograms(t)
	params, err := programs.Params()
	require.NoError(t, err)

	activator := testhelpers.RandomAddress()
	stranger := testhelpers.RandomAddress()
	require.NoError(t, programs.Activators().Add(activator))

	now := uint64(ArbitrumStartTime) + arbmath.DaysToSeconds(params.ExpiryDays)*4
	expiredAt := now - arbmath.DaysToSeconds(params.ExpiryDays) - 3600*2
	active := common.Hash{1}
	outdated := common.Hash{2}
	expired := common.Hash{3}
	require.NoError(t, programs.setProgram(outdated, Program{version: params.Version, activatedAt: hoursSinceArbitrum(now)}))
	params.Version++
	require.NoError(t, params.Save(true))
	require.NoError(t, programs.setProgram(active, Program{version: params.Version, activatedAt: hoursSinceArbitrum(now)}))
	require.NoError(t, programs.setProgram(expired, Program{version: params.Version, activatedAt: hoursSinceArbitrum(expiredAt)}))

	for _, test := range []struct {
		name      string
		codeHash  common.Hash
		caller    common.Address
		permitted bool
	}{
		{"new program, activator", common.Hash{4}, activator, true},
		{"new program, stranger", common.Hash{4}, stranger, false},
		{"active program, stranger", active, stranger, true},
		{"outdated program, stranger", outdated, stranger, true},
		{"expired program, stranger", expired, stranger, false},
		{"expired program, activator", expired, activator, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			permitted, err := programs.ActivationPermitted(test.caller, test.codeHash, now)
			require.NoError(t, err)
			require.Equal(t, test.permitted, permitted)
		})
	}

	require.NoError(t, programs.Activators().Remove(activator, gethParams.ArbosVersion_70))
	permitted, err := programs.ActivationPermitted(activator, common.Hash{4}, now)
	require.NoError(t, err)
	require.False(t, permitted)
}

func TestDeactivateProgram(t *testing.T) {
	notActivated := errors.New("not activated")
	previous := ProgramNotActivatedError
	ProgramNotActivatedError = func() error { return notActivated }
	t.Cleanup(func() { ProgramNotActivatedError = previous })

	statedb := storage.NewMemoryBackedStateDB()
	burner := newTestBurner(math.MaxUint64)
	sto := storage.NewGeth(statedb, burner)
	Initialize(gethParams.ArbosVersion_70, sto)
	programs := Open(gethParams.ArbosVersion_70, sto)
	params, err := programs.Params()
	require.NoError(t, err)

	const initCost = 500
	now := uint64(ArbitrumStartTime) + arbmath.DaysToSeconds(params.ExpiryDays)*4
	expiredAt := now - arbmath.DaysToSeconds(params.ExpiryDays) - 3600*2
	outdated := common.Hash{1}
	active := common.Hash{2}
	cached := common.Hash{3}
	expired := common.Hash{4}
	untouched := common.Hash{5}
	require.NoError(t, programs.setProgram(outdated, Program{version: params.Version, initCost: initCost, activatedAt: hoursSinceArbitrum(now)}))
	params.Version++
	require.NoError(t, params.Save(true))
	for codeHash, program := range map[common.Hash]Program{
		active:    {version: params.Version, initCost: initCost, activatedAt: hoursSinceArbitrum(now)},
		cached:    {version: params.Version, initCost: initCost, activatedAt: hoursSinceArbitrum(now), cached: true},
		expired:   {version: params.Version, initCost: initCost, activatedAt: hoursSinceArbitrum(expiredAt)},
		untouched: {version: params.Version, initCost: initCost, activatedAt: hoursSinceArbitrum(now)},
	} {
		require.NoError(t, programs.setProgram(codeHash, program))
	}
	for _, codeHash := range []common.Hash{outdated, active, cached, expired, untouched} {
		require.NoError(t, programs.moduleHashes.Set(codeHash, common.Hash{0xff}))
	}

	events := 0
	emitEvent := func() error {
		events++
		return nil
	}
	deactivate := func(codeHash common.Hash) (uint64, error) {
		before := burner.Burned()
		err := programs.DeactivateProgram(emitEvent, statedb, codeHash, now, core.NewMessageCommitContext(nil), false)
		return burner.Burned() - before, err
	}

	activeGas, err := deactivate(active)
	require.NoError(t, err)
	cachedGas, err := deactivate(cached)
	require.NoError(t, err)
	require.Equal(t, uint64(initCost), cachedGas-activeGas)
	_, err = deactivate(outdated)
	require.NoError(t, err)
	_, err = deactivate(expired)
	require.NoError(t, err)
	require.Equal(t, 4, events)

	for _, codeHash := range []common.Hash{outdated, active, cached, expired} {
		program, err := programs.getProgram(codeHash, now)
		require.NoError(t, err)
		require.Zero(t, program.version)
		require.False(t, program.cached)
		moduleHash, err := programs.moduleHashes.Get(codeHash)
		require.NoError(t, err)
		require.Equal(t, common.Hash{}, moduleHash)
		permitted, err := programs.ActivationPermitted(testhelpers.RandomAddress(), codeHash, now)
		require.NoError(t, err)
		require.False(t, permitted)
	}
	program, err := programs.getProgram(untouched, now)
	require.NoError(t, err)
	require.Equal(t, params.Version, program.version)

	_, err = deactivate(active)
	require.ErrorIs(t, err, notActivated)
	require.Equal(t, 4, events)
}
