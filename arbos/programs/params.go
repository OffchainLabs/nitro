// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package programs

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/storage"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/util/arbmath"
)

const initialMaxWasmSize = 128 * 1024 // max decompressed wasm size (programs are also bounded by compressed size)
const initialStackDepth = 4 * 65536   // 4 page stack.
const InitialFreePages = 2            // 2 pages come free (per tx).
const InitialPageGas = 1000           // linear cost per allocation.
const initialPageRamp = 620674314     // targets 8MB costing 32 million gas, minus the linear term.
const initialPageLimit = 128          // reject wasms with memories larger than 8MB.
const initialInkPrice = 10000         // 1 evm gas buys 10k ink.
const initialMaxFragmentCount = 4
const initialMinInitGas = 72       // charge 72 * 128 = 9216 gas.
const initialMinCachedGas = 11     // charge 11 *  32 = 352 gas.
const initialInitCostScalar = 50   // scale costs 1:1 (100%)
const initialCachedCostScalar = 50 // scale costs 1:1 (100%)
const initialExpiryDays = 365      // deactivate after 1 year.
const initialKeepaliveDays = 31    // wait a month before allowing reactivation.
const initialRecentCacheSize = 32  // cache the 32 most recent programs.

const v2MinInitGas = 69 // charge 69 * 128 = 8832 gas (minCachedGas will also be charged in v2).

const MinCachedGasUnits = 32 /// 32 gas for each unit
const MinInitGasUnits = 128  // 128 gas for each unit
const CostScalarPercent = 2  // 2% for each unit

const arbOS50MaxStackDepth = 22000    // Default wasmer stack depth for ArbOS 50
const arbOS60MaxWasmSize = 256 * 1024 // 256 KB max decompressed wasm size for ArbOS 60

// This struct exists to collect the many Stylus configuration parameters into a single word.
// The items here must only be modified in ArbOwner precompile methods (or in ArbOS upgrades).
type StylusParams struct {
	backingStorage   *storage.Storage
	arbosVersion     uint64 // not stored
	Version          uint16 // must only be changed during ArbOS upgrades
	InkPrice         uint24
	MaxStackDepth    uint32
	FreePages        uint16
	PageGas          uint16
	PageRamp         uint64
	PageLimit        uint16
	MinInitGas       uint8 // measured in 128-gas increments
	MinCachedInitGas uint8 // measured in 32-gas increments
	InitCostScalar   uint8 // measured in 2% increments
	CachedCostScalar uint8 // measured in 2% increments
	ExpiryDays       uint16
	KeepaliveDays    uint16
	BlockCacheSize   uint16
	MaxWasmSize      uint32
	MaxFragmentCount uint8
}

// Provides a view of the Stylus parameters. Call Save() to persist.
// Note: this method never returns nil.
func (p Programs) Params() (*StylusParams, error) {
	sto := p.backingStorage.OpenCachedSubStorage(paramsKey)

	// assume reads are warm due to the frequency of access
	if err := sto.Burner().Burn(params.WarmStorageReadCostEIP2929); err != nil {
		return &StylusParams{}, err
	}

	// paid for the reads above
	next := uint64(0)
	data := []byte{}
	take := func(count int) []byte {
		if len(data) < count {
			word := sto.GetFree(util.UintToHash(next))
			data = word[:]
			next += 1
		}
		value := data[:count]
		data = data[count:]
		return value
	}

	// order matters!
	stylusParams := &StylusParams{
		backingStorage:   sto,
		arbosVersion:     p.ArbosVersion,
		Version:          arbmath.BytesToUint16(take(2)),
		InkPrice:         arbmath.BytesToUint24(take(3)),
		MaxStackDepth:    arbmath.BytesToUint32(take(4)),
		FreePages:        arbmath.BytesToUint16(take(2)),
		PageGas:          arbmath.BytesToUint16(take(2)),
		PageRamp:         initialPageRamp,
		PageLimit:        arbmath.BytesToUint16(take(2)),
		MinInitGas:       arbmath.BytesToUint8(take(1)),
		MinCachedInitGas: arbmath.BytesToUint8(take(1)),
		InitCostScalar:   arbmath.BytesToUint8(take(1)),
		CachedCostScalar: arbmath.BytesToUint8(take(1)),
		ExpiryDays:       arbmath.BytesToUint16(take(2)),
		KeepaliveDays:    arbmath.BytesToUint16(take(2)),
		BlockCacheSize:   arbmath.BytesToUint16(take(2)),
	}
	if p.ArbosVersion >= params.ArbosVersion_40 {
		stylusParams.MaxWasmSize = arbmath.BytesToUint32(take(4))
	} else {
		stylusParams.MaxWasmSize = initialMaxWasmSize
	}
	if p.ArbosVersion >= params.ArbosVersion_StylusContractLimit {
		stylusParams.MaxFragmentCount = arbmath.BytesToUint8(take(1))
	} else {
		stylusParams.MaxFragmentCount = 0
	}
	// Slot 0 layout (32 bytes): 25 base bytes + 4 (MaxWasmSize) + 1 (MaxFragmentCount) = 30 bytes used.
	// 2 bytes remain in slot 0. A new field of ≤ 2 bytes can be appended here;
	// a larger field must start at the beginning of slot 1 with 2 bytes of explicit
	// zero-padding appended first to stay slot-aligned.
	return stylusParams, nil
}

// Writes the params to permanent storage. If persistToStorage is false, the params
// are not actually written but the equivalent storage gas is still charged.
func (p *StylusParams) Save(persistToStorage bool) error {
	if p.backingStorage == nil {
		log.Error("tried to Save invalid StylusParams")
		return errors.New("invalid StylusParams")
	}

	// order matters!
	data := arbmath.ConcatByteSlices(
		arbmath.Uint16ToBytes(p.Version),
		arbmath.Uint24ToBytes(p.InkPrice),
		arbmath.Uint32ToBytes(p.MaxStackDepth),
		arbmath.Uint16ToBytes(p.FreePages),
		arbmath.Uint16ToBytes(p.PageGas),
		arbmath.Uint16ToBytes(p.PageLimit),
		arbmath.Uint8ToBytes(p.MinInitGas),
		arbmath.Uint8ToBytes(p.MinCachedInitGas),
		arbmath.Uint8ToBytes(p.InitCostScalar),
		arbmath.Uint8ToBytes(p.CachedCostScalar),
		arbmath.Uint16ToBytes(p.ExpiryDays),
		arbmath.Uint16ToBytes(p.KeepaliveDays),
		arbmath.Uint16ToBytes(p.BlockCacheSize),
	)
	if p.arbosVersion >= params.ArbosVersion_40 {
		data = append(data, arbmath.Uint32ToBytes(p.MaxWasmSize)...)
	}
	if p.arbosVersion >= params.ArbosVersion_StylusContractLimit {
		data = append(data, arbmath.Uint8ToBytes(p.MaxFragmentCount)...)
	}
	// Slot 0 is 30/32 bytes full here. See the matching comment in Params() before adding fields.

	slot := uint64(0)
	for len(data) != 0 {
		next := arbmath.MinInt(32, len(data))
		info := data[:next]
		data = data[next:]

		word := common.Hash{}
		copy(word[:], info) // right-pad with zeros
		if persistToStorage {
			if err := p.backingStorage.SetByUint64(slot, word); err != nil {
				return err
			}
		} else {
			if err := p.backingStorage.Burner().Burn(storage.WriteCost(word)); err != nil {
				return err
			}
			if info := p.backingStorage.Burner().TracingInfo(); info != nil {
				info.RecordStorageSet(p.backingStorage.GetStorageSlot(util.UintToHash(slot)), word)
			}
		}
		slot += 1
	}
	return nil
}

func (p *StylusParams) UpgradeToVersion(version uint16) error {
	switch version {
	case 2:
		if p.Version != 1 {
			return fmt.Errorf("unexpected upgrade from %d to %d", p.Version, version)
		}
		p.Version = 2
		p.MinInitGas = v2MinInitGas
		return nil
	case 3:
		if p.Version != 2 {
			return fmt.Errorf("unexpected upgrade from %d to %d", p.Version, version)
		}
		p.Version = 3
		return nil
	case 4:
		if p.Version != 3 {
			return fmt.Errorf("unexpected upgrade from %d to %d", p.Version, version)
		}
		p.Version = 4
		return nil
	default:
		return fmt.Errorf("unsupported upgrade to %d. Only 2, 3 and 4 are supported", version)
	}
}

func (p *StylusParams) UpgradeToArbosVersion(newArbosVersion uint64) error {
	if p.arbosVersion >= newArbosVersion {
		return fmt.Errorf("unexpected arbosVersion upgrade to %d from %d", newArbosVersion, p.arbosVersion)
	}

	switch newArbosVersion {
	case params.ArbosVersion_50:
		if p.MaxStackDepth > arbOS50MaxStackDepth {
			p.MaxStackDepth = arbOS50MaxStackDepth
		}
	case params.ArbosVersion_40:
		if p.Version != 2 {
			return fmt.Errorf("unexpected arbosVersion upgrade to %d while stylus version %d", newArbosVersion, p.Version)
		}
		p.MaxWasmSize = initialMaxWasmSize
	case params.ArbosVersion_StylusContractLimit:
		p.MaxWasmSize = arbOS60MaxWasmSize
		p.MaxFragmentCount = initialMaxFragmentCount
	}

	p.arbosVersion = newArbosVersion
	return nil
}

func initStylusParams(arbosVersion uint64, sto *storage.Storage) {
	stylusParams := &StylusParams{
		backingStorage:   sto,
		arbosVersion:     arbosVersion,
		Version:          1,
		InkPrice:         initialInkPrice,
		MaxStackDepth:    initialStackDepth,
		FreePages:        InitialFreePages,
		PageGas:          InitialPageGas,
		PageRamp:         initialPageRamp,
		PageLimit:        initialPageLimit,
		MinInitGas:       initialMinInitGas,
		MinCachedInitGas: initialMinCachedGas,
		InitCostScalar:   initialInitCostScalar,
		CachedCostScalar: initialCachedCostScalar,
		ExpiryDays:       initialExpiryDays,
		KeepaliveDays:    initialKeepaliveDays,
		BlockCacheSize:   initialRecentCacheSize,
	}
	if arbosVersion >= params.ArbosVersion_60 {
		stylusParams.MaxWasmSize = arbOS60MaxWasmSize
	} else if arbosVersion >= params.ArbosVersion_40 {
		stylusParams.MaxWasmSize = initialMaxWasmSize
	}
	if arbosVersion >= params.ArbosVersion_StylusContractLimit {
		stylusParams.MaxFragmentCount = initialMaxFragmentCount
	}

	_ = stylusParams.Save(true)
}
