// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/util"
)

func TestBatchCalldataFloorGas(t *testing.T) {
	tests := []struct {
		name        string
		glamsterdam bool
		rate        uint64
		length      uint64
		nonZeros    uint64
		want        uint64
	}{
		// 10*(1000 + 900*3 + 172) + 21000
		{name: "pre-Glamsterdam", glamsterdam: false, rate: 10, length: 1000, nonZeros: 900, want: 59_720},
		// 16*(1000*4 + 752) + 15000
		{name: "Glamsterdam", glamsterdam: true, rate: 16, length: 1000, nonZeros: 900, want: 91_032},
		{name: "Glamsterdam all zero bytes", glamsterdam: true, rate: 16, length: 1000, nonZeros: 0, want: 91_032},
		{name: "pre-Glamsterdam rate 0", glamsterdam: false, rate: 0, length: 1000, nonZeros: 900, want: params.TxGas},
		{name: "Glamsterdam rate 0", glamsterdam: true, rate: 0, length: 1000, nonZeros: 900, want: 15_000},
		{name: "Glamsterdam saturates", glamsterdam: true, rate: math.MaxUint64, length: math.MaxUint64, nonZeros: 0, want: math.MaxUint64},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := batchCalldataFloorGas(test.glamsterdam, test.rate, test.length, test.nonZeros)
			if got != test.want {
				Fail(t, "floor gas", got, "want", test.want)
			}
		})
	}
}

func TestGlamsterdamCostForStats(t *testing.T) {
	if arbostypes.GlamsterdamStorageSetGas != 107_920 {
		Fail(t, "storage set gas", arbostypes.GlamsterdamStorageSetGas)
	}
	for _, stats := range []*arbostypes.BatchDataStats{
		{Length: 0, NonZeros: 0},
		{Length: 137, NonZeros: 130},
		{Length: 100_000, NonZeros: 99_000},
	} {
		diff := arbostypes.GlamsterdamCostForStats(stats) - arbostypes.LegacyCostForStats(stats)
		if want := 2 * (arbostypes.GlamsterdamStorageSetGas - params.SstoreSetGasEIP2200); diff != want {
			Fail(t, "stats", stats, "diff", diff, "want", want)
		}
	}
}

func TestGlamsterdamConstantsMatchGeth(t *testing.T) {
	checks := []struct {
		name        string
		nitro, geth uint64
	}{
		{"storage set gas", arbostypes.GlamsterdamStorageSetGas, params.StorageCreationSize*params.CostPerStateByte + params.StorageWriteAmsterdam},
		{"floor tokens per byte", glamsterdamFloorTokensPerByte, params.TxTokenPerNonZeroByte},
		{"floor base gas", glamsterdamFloorBaseGas, params.TxBaseCost2780 + params.ColdAccountAccessAmsterdam},
	}
	for _, check := range checks {
		if check.nitro != check.geth {
			Fail(t, check.name, check.nitro, "go-ethereum", check.geth)
		}
	}
}

func TestBatchPostingReportV2GasSpent(t *testing.T) {
	type batch struct {
		length, nonZeros, extraGas uint64
		legacy, glamsterdam        uint64
	}
	// Blob batch, below the floor: 42,168 or 218,008, plus 100,000 extra and 210,000 per batch.
	blob := batch{137, 130, 100_000, 352_168, 528_008}
	// 100 KB calldata batch at the floor: 16*(100,000 + 99,000*3 + 172) + 21,000 or 16*(100,000*4 + 752) + 15,000.
	calldata := batch{100_000, 99_000, 0, 6_375_752, 6_427_032}

	tests := []struct {
		name         string
		arbosVersion uint64
		batch        batch
		glamsterdam  bool
	}{
		{"blob before ArbOS 70", params.ArbosVersion_Amsterdam - 1, blob, false},
		{"blob ArbOS 70", params.ArbosVersion_Amsterdam, blob, true},
		{"calldata before ArbOS 70", params.ArbosVersion_Amsterdam - 1, calldata, false},
		{"calldata ArbOS 70", params.ArbosVersion_Amsterdam, calldata, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			evm := newMockEVMForTesting()
			state, err := arbosState.OpenArbosState(evm.StateDB, burn.NewSystemBurner(nil, false))
			Require(t, err)
			state.SetFormatVersion(test.arbosVersion)

			l1p := state.L1PricingState()
			Require(t, l1p.SetPerBatchGasCost(210_000))
			Require(t, l1p.SetParentGasFloorPerToken(16))
			Require(t, l1p.SetAmortizedCostCapBips(0))
			Require(t, l1p.SetL1FeesAvailable(big.NewInt(0)))

			poster := common.Address{0x42}
			data, err := util.PackInternalTxDataBatchPostingReportV2(
				big.NewInt(0), poster, uint64(1), test.batch.length, test.batch.nonZeros, test.batch.extraGas, big.NewInt(1),
			)
			Require(t, err)
			InternalTxBatchPostingReportV2MethodID = [4]byte(data[:4])
			Require(t, ApplyInternalTxUpdate(&types.ArbitrumInternalTx{Data: data}, state, evm))

			posterState, err := l1p.BatchPosterTable().OpenPoster(poster, false)
			Require(t, err)
			due, err := posterState.FundsDue()
			Require(t, err)
			want := test.batch.legacy
			if test.glamsterdam {
				want = test.batch.glamsterdam
			}
			if !due.IsUint64() || due.Uint64() != want {
				Fail(t, "gas spent", due, "want", want)
			}
		})
	}
}
