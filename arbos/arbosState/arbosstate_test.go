// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbosState

import (
	"bytes"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/filteredTransactions"
	"github.com/offchainlabs/nitro/arbos/storage"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/util/colors"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

func TestStorageOpenFromEmpty(t *testing.T) {
	NewArbosMemoryBackedArbOSState()
}

func TestMemoryBackingEvmStorage(t *testing.T) {
	sto := storage.NewMemoryBacked(burn.NewSystemBurner(nil, false))
	value, err := sto.Get(common.Hash{})
	Require(t, err)
	if value != (common.Hash{}) {
		Fail(t)
	}

	loc1 := util.UintToHash(99)
	val1 := util.UintToHash(1351908)

	Require(t, sto.Set(loc1, val1))
	value, err = sto.Get(common.Hash{})
	Require(t, err)
	if value != (common.Hash{}) {
		Fail(t)
	}

	value, err = sto.Get(loc1)
	Require(t, err)
	if value != val1 {
		Fail(t)
	}
}

// TestCollectTipsFreeFunction covers the stateDB-level CollectTips used by the sequencer.
func TestCollectTipsFreeFunction(t *testing.T) {
	// Below ArbOS 60 CollectTips is false even when the storage flag is set.
	config59 := chaininfo.ArbitrumDevTestChainConfig()
	config59.ArbitrumChainParams.InitialArbOSVersion = params.ArbosVersion_59
	state, statedb := NewArbosMemoryBackedArbOSStateWithConfig(config59)
	Require(t, state.SetCollectTips(true))
	collect, err := CollectTips(statedb)
	Require(t, err)
	if collect {
		Fail(t, "CollectTips = true below ArbOS 60, want false")
	}

	// From ArbOS 60 on, CollectTips reflects the stored flag.
	config := chaininfo.ArbitrumDevTestChainConfig()
	config.ArbitrumChainParams.InitialArbOSVersion = params.ArbosVersion_60
	state60, statedb60 := NewArbosMemoryBackedArbOSStateWithConfig(config)
	collect, err = CollectTips(statedb60)
	Require(t, err)
	if collect {
		Fail(t, "CollectTips = true before SetCollectTips, want false")
	}
	Require(t, state60.SetCollectTips(true))
	collect, err = CollectTips(statedb60)
	Require(t, err)
	if !collect {
		Fail(t, "CollectTips = false after SetCollectTips(true), want true")
	}
}

func newArbosStateAtVersion(version uint64) (*ArbosState, *state.StateDB, *params.ChainConfig) {
	config := chaininfo.ArbitrumDevTestChainConfig()
	config.ArbitrumChainParams.InitialArbOSVersion = version
	arbState, statedb := NewArbosMemoryBackedArbOSStateWithConfig(config)
	return arbState, statedb, config
}

func TestUpgradeArbos61To70DeploysDeterministicFactory(t *testing.T) {
	arbState, statedb, config := newArbosStateAtVersion(params.ArbosVersion_61)
	if statedb.GetCodeSize(params.DeterministicFactoryAddress) != 0 {
		Fail(t, "factory code present before ArbOS 70")
	}
	// Walks the Orbit range 62..69 and lands on 70.
	Require(t, arbState.UpgradeArbosVersion(params.ArbosVersion_70, false, statedb, config))
	if arbState.ArbOSVersion() != params.ArbosVersion_70 {
		Fail(t, "version", arbState.ArbOSVersion())
	}
	if !bytes.Equal(statedb.GetCode(params.DeterministicFactoryAddress), params.DeterministicFactoryCode) {
		Fail(t, "factory code mismatch")
	}
	if nonce := statedb.GetNonce(params.DeterministicFactoryAddress); nonce != 1 {
		Fail(t, "factory nonce", nonce)
	}
}

func TestUpgradeArbos70KeepsExistingFactoryCode(t *testing.T) {
	arbState, statedb, config := newArbosStateAtVersion(params.ArbosVersion_61)
	existing := []byte{0x60, 0x00, 0x60, 0x00, 0xf3} // PUSH1 0 PUSH1 0 RETURN
	statedb.SetCode(params.DeterministicFactoryAddress, existing, tracing.CodeChangeUnspecified)
	Require(t, arbState.UpgradeArbosVersion(params.ArbosVersion_70, false, statedb, config))
	if !bytes.Equal(statedb.GetCode(params.DeterministicFactoryAddress), existing) {
		Fail(t, "pre-existing factory code was overwritten")
	}
	if nonce := statedb.GetNonce(params.DeterministicFactoryAddress); nonce != 0 {
		Fail(t, "nonce changed for pre-existing code", nonce)
	}
}

func TestInitializeArbos70DeploysDeterministicFactory(t *testing.T) {
	arbState, statedb, _ := newArbosStateAtVersion(params.ArbosVersion_70)
	if arbState.ArbOSVersion() != params.ArbosVersion_70 {
		Fail(t, "version", arbState.ArbOSVersion())
	}
	if !bytes.Equal(statedb.GetCode(params.DeterministicFactoryAddress), params.DeterministicFactoryCode) {
		Fail(t, "factory code missing at genesis")
	}
}

func TestUpgradeArbosPastSupportedVersionFails(t *testing.T) {
	arbState, statedb, config := newArbosStateAtVersion(params.ArbosVersion_70)
	err := arbState.UpgradeArbosVersion(params.ArbosVersion_70+1, false, statedb, config)
	if !errors.Is(err, ErrFatalNodeOutOfDate) {
		Fail(t, "upgrade past the supported version succeeded or failed differently:", err)
	}
}

// TestBaseFeeFreeFunction checks that the stateDB-level BaseFee reads the same base fee as
// the ArbosState pricing accessor.
func TestBaseFeeFreeFunction(t *testing.T) {
	state, statedb := NewArbosMemoryBackedArbOSState()
	got, err := BaseFee(statedb)
	Require(t, err)
	want, err := state.L2PricingState().BaseFeeWei()
	Require(t, err)
	if got.Cmp(want) != 0 {
		Fail(t, "base fee mismatch:", got, "vs", want)
	}
}

func TestStorageBackedInt64(t *testing.T) {
	state, _ := NewArbosMemoryBackedArbOSState()
	storage := state.backingStorage
	offset := uint64(7895463)

	valuesToTry := []int64{0, 7, -7, 56487423567, -7586427647}

	for _, val := range valuesToTry {
		sbi := storage.OpenStorageBackedInt64(offset)
		Require(t, sbi.Set(val))
		sbi = storage.OpenStorageBackedInt64(offset)
		res, err := sbi.Get()
		Require(t, err)
		if val != res {
			Fail(t, val, res)
		}
	}
}

func TestStorageSlots(t *testing.T) {
	state, _ := NewArbosMemoryBackedArbOSState()
	sto := state.BackingStorage().OpenCachedSubStorage([]byte{})

	println("nil address", colors.Blue, storage.NilAddressRepresentation.String(), colors.Clear)

	a := sto.GetStorageSlot(util.IntToHash(0))
	b := sto.GetStorageSlot(util.IntToHash(1))
	c := sto.GetStorageSlot(util.IntToHash(255))
	d := sto.GetStorageSlot(util.IntToHash(256)) // should be in its own page

	if !bytes.Equal(a[:31], b[:31]) {
		Fail(t, "upper bytes are unequal", a.String(), b.String())
	}
	if !bytes.Equal(a[:31], c[:31]) {
		Fail(t, "upper bytes are unequal", a.String(), c.String())
	}
	if bytes.Equal(a[:31], d[:31]) {
		Fail(t, "upper bytes should be different", a.String(), d.String())
	}

	if a[31] != 0 || b[31] != 1 || c[31] != 255 || d[31] != 0 {
		println("offset 0\t", colors.Red, a.String(), colors.Clear)
		println("offset 1\t", colors.Red, b.String(), colors.Clear)
		println("offset 255\t", colors.Red, c.String(), colors.Clear)
		println("offset 256\t", colors.Red, d.String(), colors.Clear)
		Fail(t, "page offset mismatch")
	}
}

func BenchmarkOpenArbosStateParallel(b *testing.B) {
	_, statedb := NewArbosMemoryBackedArbOSState()
	if _, err := OpenArbosState(statedb, burn.NewSystemBurner(nil, false)); err != nil {
		b.Fatal(err)
	}
	b.SetParallelism(16)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		db := statedb.Copy()
		burner := burn.NewSystemBurner(nil, false)
		for pb.Next() {
			if _, err := OpenArbosState(db, burner); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func TestHashCacheDoesNotGrowWithDynamicKeys(t *testing.T) {
	_, statedb := NewArbosMemoryBackedArbOSState()
	burner := burn.NewSystemBurner(nil, false)
	filtered := filteredTransactions.Open(statedb, burner)
	blockNumber := uint64(0)
	exercise := func(iterations int) {
		for range iterations {
			state, err := OpenArbosState(statedb, burner)
			Require(t, err)
			ticketID, address := testhelpers.RandomHash(), testhelpers.RandomAddress()
			_, err = state.RetryableState().CreateRetryable(ticketID, 100, address, &address, big.NewInt(1), address, testhelpers.RandomSlice(100))
			Require(t, err)
			retryable, err := state.RetryableState().OpenRetryable(ticketID, 0)
			Require(t, err)
			_, err = retryable.CalculateTimeout()
			Require(t, err)
			Require(t, filtered.Add(ticketID))
			filtered.IsFilteredFree(testhelpers.RandomHash())
			_, err = state.AddressTable().Register(address)
			Require(t, err)
			_, err = state.ChainOwners().IsMember(testhelpers.RandomAddress())
			Require(t, err)
			_, err = state.Programs().ProgramCached(testhelpers.RandomHash())
			Require(t, err)
			_, err = state.Programs().Params()
			Require(t, err)
			_, err = state.L1PricingState().BatchPosterTable().AddPoster(address, address)
			Require(t, err)
			Require(t, state.ChainOwners().Add(address))
			_, err = state.SendMerkleAccumulator().Append(testhelpers.RandomHash())
			Require(t, err)
			Require(t, state.L2PricingState().AddGasConstraint(1, 1, 0))
			blockNumber++
			Require(t, state.Blockhashes().RecordNewL1Block(blockNumber, testhelpers.RandomHash(), state.ArbOSVersion()))
		}
	}
	exercise(300)
	warm := storage.HashCacheSize()
	exercise(300)
	if got := storage.HashCacheSize(); got != warm {
		Fail(t, "hash cache grew from", warm, "to", got, "entries")
	}
	const staticKeyBudget = 128
	if warm > staticKeyBudget {
		Fail(t, "hash cache holds", warm, "entries, want at most", staticKeyBudget)
	}
}
