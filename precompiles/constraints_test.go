// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package precompiles

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

func setupResourceConstraintHandles(
	t *testing.T,
) (
	*vm.EVM,
	*arbosState.ArbosState,
	*Context,
	*ArbGasInfo,
	*ArbOwner,
) {
	t.Helper()

	evm := newMockEVMForTesting()
	caller := common.BytesToAddress(crypto.Keccak256([]byte{})[:20])
	tracer := util.NewTracingInfo(evm, testhelpers.RandomAddress(), types.ArbosAddress, util.TracingDuringEVM)
	state, err := arbosState.OpenArbosState(evm.StateDB, burn.NewSystemBurner(tracer, false))
	require.NoError(t, err)

	state.L2PricingState().ArbosVersion = params.ArbosVersion_60

	arbGasInfo := &ArbGasInfo{}
	arbOwner := &ArbOwner{}

	callCtx := testContext(caller, evm)

	return evm, state, callCtx, arbGasInfo, arbOwner
}

func TestFailToSetInvalidConstraints(t *testing.T) {
	t.Parallel()

	evm, _, callCtx, _, arbOwner := setupResourceConstraintHandles(t)

	// Zero target
	err := arbOwner.SetGasPricingConstraints(callCtx, evm, [][3]uint64{{0, 17, 1000}})
	require.Error(t, err)

	// Zero adjustment window
	err = arbOwner.SetGasPricingConstraints(callCtx, evm, [][3]uint64{{10_000_000, 0, 0}})
	require.Error(t, err)
}

func TestSetLegacyBacklog(t *testing.T) {
	t.Parallel()

	evm, _, callCtx, arbGasInfo, arbOwner := setupResourceConstraintHandles(t)

	backlog, err := arbGasInfo.GetGasBacklog(callCtx, evm)
	require.NoError(t, err)
	require.Equal(t, uint64(0), backlog)

	newBacklog := uint64(80_000)
	err = arbOwner.SetGasBacklog(callCtx, evm, newBacklog)
	require.NoError(t, err)

	backlog, err = arbGasInfo.GetGasBacklog(callCtx, evm)
	require.NoError(t, err)
	require.Equal(t, newBacklog, backlog)
}

func TestConstraintsStorage(t *testing.T) {
	t.Parallel()

	evm, state, callCtx, arbGasInfo, arbOwner := setupResourceConstraintHandles(t)

	// Set constraints
	constraints := [][3]uint64{
		{30_000_000, 1, 800_000},     // short-term
		{15_000_000, 102, 1_600_000}, // long-term
	}
	err := arbOwner.SetGasPricingConstraints(callCtx, evm, constraints)
	require.NoError(t, err)

	// Verify constraints are stored correctly
	length, err := state.L2PricingState().GasConstraintsLength()
	require.NoError(t, err)
	require.Equal(t, uint64(2), length)

	first := state.L2PricingState().OpenGasConstraintAt(0)
	second := state.L2PricingState().OpenGasConstraintAt(1)

	firstTarget, err := first.Target()
	require.NoError(t, err)
	require.Equal(t, uint64(30_000_000), firstTarget)

	firstWindow, err := first.AdjustmentWindow()
	require.NoError(t, err)
	require.Equal(t, uint64(1), firstWindow)

	firstBacklog, err := first.Backlog()
	require.NoError(t, err)
	require.Equal(t, uint64(800_000), firstBacklog)

	secondTarget, err := second.Target()
	require.NoError(t, err)
	require.Equal(t, uint64(15_000_000), secondTarget)

	secondWindow, err := second.AdjustmentWindow()
	require.NoError(t, err)
	require.Equal(t, uint64(102), secondWindow)

	secondBacklog, err := second.Backlog()
	require.NoError(t, err)
	require.Equal(t, uint64(1_600_000), secondBacklog)

	// Get constraints and verify
	result, err := arbGasInfo.GetGasPricingConstraints(callCtx, evm)
	require.NoError(t, err)
	require.Equal(t, 2, len(result))
	require.Equal(t, uint64(30_000_000), result[0][0])
	require.Equal(t, uint64(1), result[0][1])
	require.Equal(t, uint64(15_000_000), result[1][0])
	require.Equal(t, uint64(102), result[1][1])

	// Set new constraints
	constraints = [][3]uint64{
		{7_000_000, 12, 50_000_000},
	}
	err = arbOwner.SetGasPricingConstraints(callCtx, evm, constraints)
	require.NoError(t, err)

	// Verify old constraints are cleared and new constraint is stored correctly
	length, err = state.L2PricingState().GasConstraintsLength()
	require.NoError(t, err)
	require.Equal(t, uint64(1), length)

	first = state.L2PricingState().OpenGasConstraintAt(0)
	target, err := first.Target()
	require.NoError(t, err)
	window, err := first.AdjustmentWindow()
	require.NoError(t, err)
	require.Equal(t, uint64(7_000_000), target)
	require.Equal(t, uint64(12), window)

	result, err = arbGasInfo.GetGasPricingConstraints(callCtx, evm)
	require.NoError(t, err)
	require.Equal(t, len(result), 1)
	require.Equal(t, result[0][0], uint64(7_000_000))
	require.Equal(t, result[0][1], uint64(12))
	require.Equal(t, result[0][2], uint64(50_000_000))
}

func TestConstraintsBacklogUpdate(t *testing.T) {
	t.Parallel()

	evm, state, callCtx, arbGasInfo, arbOwner := setupResourceConstraintHandles(t)

	// Set constraints
	constraints := [][3]uint64{
		{30_000_000, 1, 0},        // short-term
		{15_000_000, 86400, 8000}, // long-term
	}
	err := arbOwner.SetGasPricingConstraints(callCtx, evm, constraints)
	require.NoError(t, err)

	err = state.L2PricingState().OpenGasConstraintAt(0).SetBacklog(5_000_000)
	require.NoError(t, err)
	err = state.L2PricingState().OpenGasConstraintAt(1).SetBacklog(10_000_000)
	require.NoError(t, err)

	// Verify backlogs are updated correctly
	result, err := arbGasInfo.GetGasPricingConstraints(callCtx, evm)
	require.NoError(t, err)
	require.Equal(t, 2, len(result))
	require.Equal(t, uint64(5_000_000), result[0][2])
	require.Equal(t, uint64(10_000_000), result[1][2])
}

func TestEnableAndDisableMultiConstraints(t *testing.T) {
	t.Parallel()

	evm, state, callCtx, _, arbOwner := setupResourceConstraintHandles(t)

	// Initially single-gas constraints should be disabled
	gasModel, err := state.L2PricingState().GasModelToUse()
	require.NoError(t, err)
	require.Equal(t, l2pricing.GasModelLegacy, gasModel)

	// Set gas constraints to enable single-gas constraints
	constraints := [][3]uint64{
		{30_000_000, 1, 800_000},
		{15_000_000, 102, 1_600_000},
	}
	err = arbOwner.SetGasPricingConstraints(callCtx, evm, constraints)
	require.NoError(t, err)

	gasModel, err = state.L2PricingState().GasModelToUse()
	require.NoError(t, err)
	require.Equal(t, l2pricing.GasModelSingleGasConstraints, gasModel)

	// Multi-gas constraints are not supported, so only clearing them succeeds
	mgConstraints := []MultiGasConstraint{
		{
			Resources: []WeightedResource{
				{Resource: 1, Weight: 5},
				{Resource: 3, Weight: 7},
			},
			AdjustmentWindowSecs: 12,
			TargetPerSec:         7_000_000,
			Backlog:              50_000_000,
		},
	}

	err = arbOwner.SetMultiGasPricingConstraints(callCtx, evm, mgConstraints)
	require.Error(t, err)

	err = arbOwner.SetMultiGasPricingConstraints(callCtx, evm, []MultiGasConstraint{})
	require.NoError(t, err)

	gasModel, err = state.L2PricingState().GasModelToUse()
	require.NoError(t, err)
	require.Equal(t, l2pricing.GasModelSingleGasConstraints, gasModel)

	// Clear gas constraints to disable single-gas constraints
	err = arbOwner.SetGasPricingConstraints(callCtx, evm, [][3]uint64{})
	require.NoError(t, err)

	gasModel, err = state.L2PricingState().GasModelToUse()
	require.NoError(t, err)
	require.Equal(t, l2pricing.GasModelLegacy, gasModel)
}
