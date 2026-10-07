// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
)

// AddTransactionFilterer lets account add hashes to the onchain transaction
// filter. It sends from Owner, a chain owner unless the scenario sets WithoutChainOwner.
func (h *L2Handle) AddTransactionFilterer(account string) {
	h.e.t.Helper()
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, h.Client)
	h.e.Require(err, "NewArbOwner")
	opts := h.TransactOpts("Owner")
	tx, err := arbOwner.AddTransactionFilterer(&opts, h.Info.GetAddress(account))
	h.e.Require(err, "AddTransactionFilterer")
	h.EnsureTxSucceeded(tx)
}

// AddFilteredTransaction adds hash to the onchain filter as filterer. A delayed
// sequencer halted on hash resumes once hash is in the filter.
func (h *L2Handle) AddFilteredTransaction(filterer string, hash common.Hash) {
	h.e.t.Helper()
	manager, err := precompilesgen.NewArbFilteredTransactionsManager(types.ArbFilteredTransactionsManagerAddress, h.Client)
	h.e.Require(err, "NewArbFilteredTransactionsManager")
	opts := h.TransactOpts(filterer)
	tx, err := manager.AddFilteredTransaction(&opts, hash)
	h.e.Require(err, "AddFilteredTransaction")
	h.EnsureTxSucceeded(tx)
}
