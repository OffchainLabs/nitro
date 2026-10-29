// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"github.com/ethereum/go-ethereum/core/types"
)

// TxExecution is what the block builder reports for a user transaction the moment it has
// executed, before its block is complete. Header and Receipt point at the live block state,
// which the builder keeps modifying until the block is finished, so a hook must copy what it
// keeps and must not retain them past the call.
type TxExecution struct {
	// Set by the block builder.
	Header  *types.Header      // the block under construction
	Tx      *types.Transaction // the user transaction
	Receipt *types.Receipt     // provisional; its position in the block is Receipt.TransactionIndex
	// Set by the sequencer.
	PGARound    uint64 // the priority auction round the tx was included in, 0 without PGA
	Timeboosted bool   // whether the tx came through the express lane
}
