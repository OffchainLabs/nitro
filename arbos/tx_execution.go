// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"github.com/ethereum/go-ethereum/core/types"
)

// TxExecution is a user transaction that has executed in a block still under construction.
// Header and Receipt point at live block state: copy whatever outlives the hook call.
type TxExecution struct {
	Header  *types.Header
	Tx      *types.Transaction
	Receipt *types.Receipt
	// L1BlockNumber is the block's L1 block number as ArbOS state holds it, which is what the
	// tx saw as block.number. The Header's copy still carries the parent's number until
	// FinalizeBlock writes the header, so it must not be read before then.
	L1BlockNumber uint64
	Timeboosted   bool // set by the sequencer, not the block builder
}
