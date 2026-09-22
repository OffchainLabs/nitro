// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gas

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
)

var infraFeeTests = []systest.Scenario{
	systest.Test(testRunInfraFee, systest.MinArbOS(params.ArbosVersion_5)),
}

// testRunInfraFee verifies that once an infra fee account is set, L2 gas revenue
// is routed to it and the network fee account is left untouched.
func testRunInfraFee(env *systest.Env) {
	ownerAuth := env.L2.TransactOpts("Owner")
	networkFeeAddr := networkFeeAccount(env)

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)

	// Any address distinct from the network fee account will do.
	infraFeeAddr := common.BytesToAddress(crypto.Keccak256([]byte{3, 2, 6}))
	tx, err := arbOwner.SetInfraFeeAccount(&ownerAuth, infraFeeAddr)
	env.Require(err, "SetInfraFeeAccount")
	env.L2.EnsureTxSucceeded(tx)

	_, deployTx, simple, err := localgen.DeploySimple(&ownerAuth, env.L2.Client)
	env.Require(err)
	env.L2.EnsureTxSucceeded(deployTx)

	networkBefore := env.L2.BalanceAt(networkFeeAddr)
	infraBefore := env.L2.BalanceAt(infraFeeAddr)

	tx, err = simple.Increment(&ownerAuth)
	env.Require(err, "Increment")
	receipt := env.L2.EnsureTxSucceeded(tx)

	// Routing credits the infra account min(minBaseFee, basefee) per compute gas,
	// and base fee sits at the floor for a scenario this small.
	minBaseFee := arbmath.UintToBig(l2pricing.InitialMinimumBaseFeeWei)
	expectedInfra := arbmath.BigAdd(infraBefore, expectedRevenue(minBaseFee, receipt))

	env.EqualBig(networkBefore, env.L2.BalanceAt(networkFeeAddr), "network fee account should not be credited")
	env.EqualBig(expectedInfra, env.L2.BalanceAt(infraFeeAddr), "infra fee account revenue")
}
