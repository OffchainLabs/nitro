// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package filtering holds the address and transaction filtering scenarios.
package filtering

import (
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// withFilteredDelayedSequencing runs a sequencer whose delayed sequencer halts on
// a delayed tx that touches a filtered address, until its hash is in the onchain filter.
var withFilteredDelayedSequencing = systest.Compose(
	systest.WithL1(),
	systest.WithArbOS(params.ArbosVersion_TransactionFiltering),
	systest.WithArbOSInit(params.ArbOSInit{TransactionFilteringEnabled: true}),
	systest.WithNodeConfigOverride(func(c *arbnode.Config) { c.DelayedSequencer.FinalizeDistance = 1 }),
	// v1's test config. The default 30s full retry is also how long a halted
	// sequencer takes to ask a late transaction-filterer service again.
	systest.WithExecConfigOverride(func(c *gethexec.Config) { c.TransactionFiltering.FilteredTxFullRetryInterval = time.Second }),
	systest.WithAddressFilter(),
)

func requireFilteredError(env *systest.Env, err error, what string) {
	env.ErrorContains(err, state.ChainPolicyRejectionMessage, "%s should be filtered", what)
}

// requireFilteredSend sends a tx signed through Info and requires the node to
// filter it. The sender's nonce in Info is given back.
func requireFilteredSend(env *systest.Env, tx *types.Transaction, what string) {
	requireFilteredError(env, env.L2.TrySend(tx), what)
}

// addFilterer creates Filterer, funds it and lets it add hashes to the onchain filter.
func addFilterer(env *systest.Env) {
	env.L2.Info.GenerateAccount("Filterer")
	env.L2.TransferBalance("Owner", "Filterer", big.NewInt(1e18))
	env.L2.AddTransactionFilterer("Filterer")
}

func deployAddressFilterTest(env *systest.Env, auth *bind.TransactOpts) (common.Address, *localgen.AddressFilterTest) {
	addr, tx, contract, err := localgen.DeployAddressFilterTest(auth, env.L2.Client)
	env.L2.Succeeds(tx, err)
	return addr, contract
}
