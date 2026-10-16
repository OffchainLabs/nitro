// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"github.com/ethereum/go-ethereum/core/types"
)

// SequenceInOneBlock sequences txs into one block through the sequencer's
// filters, bypassing its queue. The block always takes its parent's timestamp.
// It returns each tx's error in input order, nil for an included tx, and a nil
// block when every tx fails.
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
	msg, block, err := h.ExecNode.ExecEngine.SequenceTransactions(header, hooks)
	h.e.Require(err, "%s SequenceTransactions", h.name)
	if msg != nil {
		h.e.Require(h.Consensus.TxStreamer.WriteSequencedMsg(msg), "%s WriteSequencedMsg", h.name)
		h.e.Require(h.ExecNode.AppendLastSequencedBlock(), "%s AppendLastSequencedBlock", h.name)
	}
	seq.DispatchPendingFilteredTxReportsForTest(nil)

	results := hooks.SequencedTxes()
	h.e.Equal(len(txs), len(results), "%s sequencing results per tx", h.name)
	errs := make([]error, len(results))
	for i, res := range results {
		errs[i] = res.Err
	}
	return block, errs
}
