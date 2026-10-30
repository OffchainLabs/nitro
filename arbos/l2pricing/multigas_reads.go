// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package l2pricing

import (
	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/arbos/storage"
)

// Replay binaries for ArbOS 60 up to 70 may predate the removal of multi-gas pricing
// and still read its state: the deployed ArbOS 60 and 61 ones do, and so may Orbit
// chains' custom versions 62 to 69. The node reads the same slots only to record them
// as validation inputs. Nonzero values can no longer be priced and are reported.
var (
	multiGasConstraintsKey = []byte{1}
	multiGasFeesKey        = []byte{2}
)

// MultiGasResourceKinds is the number of multi-gas resource kinds: Unknown, Computation,
// HistoryGrowth, StorageAccessRead, StorageAccessWrite, StorageGrowth, SingleDim,
// L2Calldata, and WasmComputation.
const MultiGasResourceKinds = 9

// ReadMultiGasConstraintsLength reads the multi-gas constraints vector length.
func (ps *L2PricingState) ReadMultiGasConstraintsLength() error {
	length, err := storage.OpenSubStorageVector(ps.storage.OpenSubStorage(multiGasConstraintsKey)).Length()
	if err != nil {
		return err
	}
	if length != 0 {
		log.Error("Multi-gas pricing constraints are configured but no longer supported", "count", length)
	}
	return nil
}

// ReadMultiGasCurrentFees reads the current-block base fee of every multi-gas resource kind.
func (ps *L2PricingState) ReadMultiGasCurrentFees() error {
	fees := ps.storage.OpenSubStorage(multiGasFeesKey)
	for kind := range uint64(MultiGasResourceKinds) {
		// Current-block fees follow the next-block fees.
		slot := fees.OpenStorageBackedBigInt(MultiGasResourceKinds + kind)
		fee, err := slot.Get()
		if err != nil {
			return err
		}
		if fee.Sign() != 0 {
			log.Error("Multi-gas base fee is set but no longer supported", "kind", kind, "fee", fee)
		}
	}
	return nil
}
