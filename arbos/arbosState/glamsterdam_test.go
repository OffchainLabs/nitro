// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbosState

import (
	"testing"

	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/l1pricing"
)

func TestArbOS70PerBatchGasCost(t *testing.T) {
	arbState, _, _ := newArbosStateAtVersion(params.ArbosVersion_70)
	got, err := arbState.L1PricingState().PerBatchGasCost()
	Require(t, err)
	if got != l1pricing.InitialPerBatchGasCostV70 {
		Fail(t, "new chain per-batch gas cost", got, "want", l1pricing.InitialPerBatchGasCostV70)
	}

	arbState, statedb, config := newArbosStateAtVersion(params.ArbosVersion_61)
	Require(t, arbState.L1PricingState().SetPerBatchGasCost(480_000))
	Require(t, arbState.UpgradeArbosVersion(params.ArbosVersion_70, false, statedb, config))
	got, err = arbState.L1PricingState().PerBatchGasCost()
	Require(t, err)
	if got != 480_000 {
		Fail(t, "upgraded chain per-batch gas cost", got, "want", 480_000)
	}
}
