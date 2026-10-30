// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package filtering holds the address and transaction filtering scenarios.
package filtering

import (
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func requireFilteredError(env *systest.Env, err error, what string) {
	env.ErrorContains(err, state.ChainPolicyRejectionMessage, "%s should be filtered", what)
}

// requireFilteredSend sends a tx signed through Info and requires the node to
// filter it. The sender's nonce in Info is given back.
func requireFilteredSend(env *systest.Env, tx *types.Transaction, what string) {
	requireFilteredError(env, env.L2.TrySend(tx), what)
}

func deployAddressFilterTest(env *systest.Env, auth *bind.TransactOpts) (common.Address, *localgen.AddressFilterTest) {
	addr, tx, contract, err := localgen.DeployAddressFilterTest(auth, env.L2.Client)
	env.L2.Succeeds(tx, err)
	return addr, contract
}
