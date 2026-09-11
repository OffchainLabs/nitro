// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package mel

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
)

// RPCNamespace is where a MEL provider serves its read/query API.
const RPCNamespace = "meldataprovider"

// SequencerMessageResult carries a Go multi-return, which JSON-RPC cannot.
type SequencerMessageResult struct {
	Data      []byte      `json:"data"`
	BlockHash common.Hash `json:"blockHash"`
}

// FinalizedDelayedResult carries ErrDelayedMessageNotYetFinalized in-band as NotYetFinalized, so
// ParentChainBlockNumber (which the delayed sequencer needs) survives; an error would drop it.
type FinalizedDelayedResult struct {
	Message                *arbostypes.L1IncomingMessage `json:"message"`
	AfterInboxAcc          common.Hash                   `json:"afterInboxAcc"`
	ParentChainBlockNumber uint64                        `json:"parentChainBlockNumber"`
	NotYetFinalized        bool                          `json:"notYetFinalized"`
}

// FindInboxBatchResult carries a Go multi-return, which JSON-RPC cannot.
type FindInboxBatchResult struct {
	SeqNum uint64 `json:"seqNum"`
	Found  bool   `json:"found"`
}
