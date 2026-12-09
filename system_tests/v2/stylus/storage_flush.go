// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"bytes"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func init() {
	systest.Test(testRunStylusStorageFlush, systest.Named("StylusStorageFlushPublishedMachine"),
		systest.WithL1(), systest.WithSequencer(systest.Validates()), systest.WithValidatorKind(systest.ValidatorArbitrator),
		systest.WithModuleRoot(systest.PublishedRelease().Machine), systest.WithArbOS(params.ArbosVersion_51),
		withMinedReverts)
}

// testRunStylusStorageFlush asserts that the stylusTracer records a storage cache flush only when
// the call has gas to finish it, on blocks the published machine validates.
func testRunStylusStorageFlush(env *systest.Env) {
	// The gas limits below budget execution alone, with no L1 poster cost on top.
	zeroL1Price(env)
	program := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	slot := common.BytesToHash(bytes.Repeat([]byte{0x22}, common.HashLength))
	store := func(value byte) []byte {
		return systest.MulticallAppendStore(systest.MulticallEmptyArgs(), slot, common.BytesToHash(bytes.Repeat([]byte{value}, common.HashLength)), false, true)
	}

	// Warming the slot keeps SSTORE pricing the same across the cases below.
	env.L2.Send(env.L2.Info.PrepareTxTo("Owner", &program, 32_000_000, nil, store(0x30)))

	cases := []struct {
		gasLimit    uint64
		shouldFlush bool
	}{
		{200_000, true}, {200_000, true}, {200_000, true},
		{38_000, false}, {38_000, false}, {38_000, false},
	}
	for i, c := range cases {
		tx := env.L2.Info.PrepareTxTo("Owner", &program, c.gasLimit, nil, store(byte(0x31+i)))
		if c.shouldFlush {
			env.L2.Send(tx)
		} else {
			env.L2.Reverts(tx, env.L2.TrySend(tx))
		}
		_, flushed := hostioInkUsage(env, tx)["storage_flush_cache"]
		env.Equal(c.shouldFlush, flushed, "case %d at %d gas: storage_flush_cache traced", i, c.gasLimit)
	}

	env.Equal([]common.Hash{common.HexToHash(systest.PublishedRelease().Machine)},
		env.L2.Consensus().BlockValidator.GetModuleRootsToValidate(), "validated module roots")
}
