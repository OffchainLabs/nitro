// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package l2pricing

import (
	"fmt"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/storage"
)

func toGwei(wei *big.Int) string {
	gweiDivisor := big.NewInt(params.GWei)
	weiRat := new(big.Rat).SetInt(wei)
	gweiDivisorRat := new(big.Rat).SetInt(gweiDivisor)
	gweiRat := new(big.Rat).Quo(weiRat, gweiDivisorRat)
	return gweiRat.FloatString(3)
}

func TestCompareLegacyPricingModelWithSingleGasConstraints(t *testing.T) {
	pricing := PricingForTest(t)

	// In this test, we don't check for storage set errors because they won't happen and they
	// are not the focus of the test.

	// Set the speed limit
	_ = pricing.SetSpeedLimitPerSecond(InitialSpeedLimitPerSecondV6)

	// Compare the basefee for both models with different backlogs
	var backlogs = []uint64{0}
	for i := range uint64(9) {
		backlogs = append(backlogs, 1_000_000*(1+i))
		backlogs = append(backlogs, 10_000_000*(1+i))
		backlogs = append(backlogs, 100_000_000*(1+i))
		backlogs = append(backlogs, 1_000_000_000*(1+i))
		backlogs = append(backlogs, 10_000_000_000*(1+i))
	}

	slices.Sort(backlogs)
	for timePassed := range uint64(100) {
		for _, backlog := range backlogs {
			_ = pricing.gasBacklog.Set(backlog)

			// Initialize with a single constraint based on the legacy model
			_ = pricing.setGasConstraintsFromLegacy()

			pricing.updatePricingModelLegacy(timePassed)
			legacyPrice, _ := pricing.baseFeeWei.Get()

			pricing.updatePricingModelSingleConstraints(timePassed)
			multiPrice, _ := pricing.baseFeeWei.Get()

			if timePassed == 0 {
				fmt.Printf("backlog=%vM\tlegacy=%v gwei\tmultiConstraints=%v gwei\ttimePassed=%v\n",
					backlog/1_000_000, toGwei(legacyPrice), toGwei(multiPrice), timePassed)
			}

			if multiPrice.Cmp(legacyPrice) != 0 {
				t.Errorf("wrong result: backlog=%v, timePassed=%v, multiPrice=%v, legacyPrice=%v",
					backlog, timePassed, multiPrice, legacyPrice)
			}
		}
	}
}

// Use huge backlog and zero timePassed to ensure the updatePricingModel re-calculates base-fee
const benchmarkBacklog = 1_000_000_000
const benchmarkTimePassed = 0

func setupBenchmarkPricingModel(b *testing.B) *L2PricingState {
	sto := storage.NewMemoryBacked(burn.NewSystemBurner(nil, false))
	if err := InitializeL2PricingState(sto); err != nil {
		b.Fatal(err)
	}
	return OpenL2PricingState(sto, params.ArbosVersion_60)
}

func BenchmarkUpdatePricing_Legacy(b *testing.B) {
	pricing := setupBenchmarkPricingModel(b)

	if err := pricing.SetSpeedLimitPerSecond(InitialSpeedLimitPerSecondV6); err != nil {
		b.Fatal(err)
	}
	if err := pricing.gasBacklog.Set(benchmarkBacklog); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for b.Loop() {
		pricing.UpdatePricingModel(benchmarkTimePassed)
	}
}

func BenchmarkUpdatePricing_SingleGas_1Constraint(b *testing.B) {
	pricing := setupBenchmarkPricingModel(b)

	if err := pricing.AddGasConstraint(7_000_000, 12, benchmarkBacklog); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for b.Loop() {
		pricing.UpdatePricingModel(benchmarkTimePassed)
	}
}

func BenchmarkUpdatePricing_SingleGas_6Constraints(b *testing.B) {
	pricing := setupBenchmarkPricingModel(b)

	targets := []uint64{60_000_000, 41_000_000, 29_000_000, 20_000_000, 14_000_000, 10_000_000}
	windows := []uint64{9, 52, 329, 2_105, 13_485, 86_400}
	for i := range targets {
		if err := pricing.AddGasConstraint(targets[i], windows[i], benchmarkBacklog); err != nil {
			b.Fatal(err)
		}
	}

	b.ResetTimer()
	for b.Loop() {
		pricing.UpdatePricingModel(benchmarkTimePassed)
	}
}
