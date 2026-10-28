// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// TxExecution is what a ProvisionalReceiptAtExecution submitter receives: everything known about the
// transaction the moment it has executed, before its block is complete. Header and Receipt
// point at the live block state until Snapshot is taken; the block builder keeps modifying
// both until the block is finished.
type TxExecution struct {
	// Set by the block builder.
	Header  *types.Header      // the block under construction
	Tx      *types.Transaction // the user transaction
	Receipt *types.Receipt     // provisional; its position in the block is Receipt.TransactionIndex
	// Set by the sequencer.
	PGARound    uint64 // the priority auction round the tx was included in, 0 without PGA
	Timeboosted bool   // whether the tx came through the express lane
}

// Snapshot returns a copy that shares no mutable memory with the live block: Receipt through
// copyReceipt and Header through types.CopyHeader. Tx is immutable and shared.
func (e TxExecution) Snapshot() *TxExecution {
	cp := e
	cp.Receipt = copyReceipt(e.Receipt)
	if e.Header != nil {
		cp.Header = types.CopyHeader(e.Header)
	}
	return &cp
}

// copyReceipt returns a deep copy of r that shares no mutable memory with it. The block
// builder keeps modifying a receipt until the block is finished, so a receipt handed out
// early must be copied first.
func copyReceipt(r *types.Receipt) *types.Receipt {
	if r == nil {
		return nil
	}
	cp := *r
	if r.PostState != nil {
		cp.PostState = append([]byte(nil), r.PostState...)
	}
	cp.EffectiveGasPrice = copyBig(r.EffectiveGasPrice)
	cp.BlobGasPrice = copyBig(r.BlobGasPrice)
	cp.BlockNumber = copyBig(r.BlockNumber)
	if r.Logs != nil {
		cp.Logs = make([]*types.Log, len(r.Logs))
		for i, l := range r.Logs {
			cp.Logs[i] = copyLog(l)
		}
	}
	return &cp
}

// copyLog keeps an empty topic list empty rather than nil: a LOG0 log has no topics, and
// clients reject a log whose topics encode as null.
func copyLog(l *types.Log) *types.Log {
	if l == nil {
		return nil
	}
	cp := *l
	if l.Topics != nil {
		cp.Topics = append([]common.Hash{}, l.Topics...)
	}
	if l.Data != nil {
		cp.Data = append([]byte(nil), l.Data...)
	}
	return &cp
}

func copyBig(b *big.Int) *big.Int {
	if b == nil {
		return nil
	}
	return new(big.Int).Set(b)
}
