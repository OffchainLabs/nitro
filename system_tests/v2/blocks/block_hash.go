// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package blocks

import (
	"github.com/ethereum/go-ethereum/accounts/abi/bind"

	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// WithL1() is used because Arbitrum resolves block.number to the L1
// block number. Nothing here drives the L1; it only has to exist.
var blockHashTests = []systest.Scenario{
	systest.Test(testRunBlockHash, systest.WithL1()),
}

func testRunBlockHash(env *systest.Env) {
	auth := env.L2.TransactOpts("Faucet")

	_, tx, simple, err := localgen.DeploySimple(&auth, env.L2.Client)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	_, err = simple.CheckBlockHashes(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
}
