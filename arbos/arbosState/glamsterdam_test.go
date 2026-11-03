// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbosState

import (
	"testing"

	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbos/l1pricing"
)

func TestArbOS70PerBatchGasCost(t *testing.T) {
	arbState, _, _ := newArbosStateAtVersion(params.ArbosVersion_70)
	got, err := arbState.L1PricingState().PerBatchGasCost()
	Require(t, err)
	if got != l1pricing.InitialPerBatchGasCostV70 {
		Fail(t, "new chain per-batch gas cost", got, "want", l1pricing.InitialPerBatchGasCostV70)
	}

	for _, test := range []struct {
		name   string
		before int64
		want   int64
	}{
		{"compensated chain", l1pricing.GlamsterdamCompensatedPerBatchGasCost, l1pricing.InitialPerBatchGasCostV70},
		{"default chain", l1pricing.InitialPerBatchGasCostV12, l1pricing.InitialPerBatchGasCostV12 - int64(arbostypes.GlamsterdamBatchPostingGasIncrease)},
		{"below the increase", 100_000, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			arbState, statedb, config := newArbosStateAtVersion(params.ArbosVersion_61)
			Require(t, arbState.L1PricingState().SetPerBatchGasCost(test.before))
			Require(t, arbState.UpgradeArbosVersion(params.ArbosVersion_70, false, statedb, config))
			got, err := arbState.L1PricingState().PerBatchGasCost()
			Require(t, err)
			if got != test.want {
				Fail(t, "upgraded chain per-batch gas cost", got, "want", test.want)
			}
		})
	}
}

func TestArbOS70ParentGasFloorPerToken(t *testing.T) {
	arbState, _, _ := newArbosStateAtVersion(params.ArbosVersion_70)
	got, err := arbState.L1PricingState().ParentGasFloorPerToken()
	Require(t, err)
	if got != 0 {
		Fail(t, "new chain parent gas floor per token", got, "want", 0)
	}

	for _, test := range []struct {
		name   string
		before uint64
		want   uint64
	}{
		{"EIP-7623 price", params.TxCostFloorPerToken, params.TxCostFloorPerToken7976},
		{"no floor", 0, 0},
		{"custom price", 12, 12},
		{"already EIP-7976 price", params.TxCostFloorPerToken7976, params.TxCostFloorPerToken7976},
	} {
		t.Run(test.name, func(t *testing.T) {
			arbState, statedb, config := newArbosStateAtVersion(params.ArbosVersion_61)
			Require(t, arbState.L1PricingState().SetParentGasFloorPerToken(test.before))
			Require(t, arbState.UpgradeArbosVersion(params.ArbosVersion_70, false, statedb, config))
			got, err := arbState.L1PricingState().ParentGasFloorPerToken()
			Require(t, err)
			if got != test.want {
				Fail(t, "upgraded chain parent gas floor per token", got, "want", test.want)
			}
		})
	}
}
