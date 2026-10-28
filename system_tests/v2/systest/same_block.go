// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"errors"

	"github.com/ethereum/go-ethereum/core/types"
)

var ErrNotSequenced = errors.New("not sequenced: block size or gas limit reached")

// SequenceInOneBlock sequences txs into one block through the sequencer's
// filters, bypassing its queue. The block always takes its parent's timestamp.
// It returns one error per tx in input order, ErrNotSequenced for a tx it
// never tried, and a nil block when no tx is included.
func (h *L2Handle) SequenceInOneBlock(txs ...*types.Transaction) (*types.Block, []error) {
	h.e.t.Helper()
	h.e.True(h.ExecNode != nil && h.ExecNode.Sequencer != nil, "%s doesn't sequence in process", h.name)
	seq := h.ExecNode.Sequencer
	// The deferred Activate would turn a standby or forwarding node into a second sequencer.
	h.e.True(seq.IsActive(), "%s isn't the active sequencer", h.name)
	seq.Pause()
	defer seq.Activate()

	header, hooks := seq.MakeSameBlockSequencingHooksAndHeaderForTest(nil, txs)
	header.Timestamp = h.HeaderByNumber(nil).Time
	var block *types.Block
	h.Consensus.TxStreamer.RunAsSequencingTurnForTest(nil, func() {
		msg, sequencedBlock, err := h.ExecNode.ExecEngine.SequenceTransactions(header, hooks)
		h.e.Require(err, "%s SequenceTransactions", h.name)
		block = sequencedBlock
		if msg != nil {
			h.e.Require(h.Consensus.TxStreamer.WriteSequencedMsg(msg), "%s WriteSequencedMsg", h.name)
			h.e.Require(h.ExecNode.AppendLastSequencedBlock(), "%s AppendLastSequencedBlock", h.name)
		}
	})
	seq.DispatchPendingFilteredTxReportsForTest(nil)

	// The sequencer skips txs that don't fit but keeps input order for the rest.
	errs := make([]error, len(txs))
	i := 0
	for _, res := range hooks.SequencedTxes() {
		for ; txs[i].Hash() != res.Tx.Hash(); i++ {
			errs[i] = ErrNotSequenced
		}
		errs[i] = res.Err
		i++
	}
	for ; i < len(txs); i++ {
		errs[i] = ErrNotSequenced
	}
	return block, errs
}
