// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package l2pricing

import (
	"testing"

	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/storage"
)

// GasModelToUse reads the single-gas constraint count, plus the multi-gas one from
// ArbOS 60 up to 70.
func TestGasModelToUseReadsMultiGasCount(t *testing.T) {
	for _, tc := range []struct {
		version uint64
		reads   uint64
	}{
		{params.ArbosVersion_59, 1},
		{params.ArbosVersion_60, 2},
		{params.ArbosVersion_61, 2},
		{62, 2},
		{69, 2},
		{params.ArbosVersion_70, 1},
	} {
		burner := burn.NewSystemBurner(nil, false)
		sto := storage.NewMemoryBacked(burner)
		Require(t, InitializeL2PricingState(sto))
		pricing := OpenL2PricingState(sto, tc.version)
		before := burner.Burned()
		_, err := pricing.GasModelToUse()
		Require(t, err)
		if reads := (burner.Burned() - before) / storage.StorageReadCost; reads != tc.reads {
			t.Errorf("ArbOS %d: got %d reads, want %d", tc.version, reads, tc.reads)
		}
	}
}
