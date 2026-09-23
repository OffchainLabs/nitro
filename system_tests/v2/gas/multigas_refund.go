// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gas

import (
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/arbitrum/multigas"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var multiGasRefundTests = []systest.Scenario{
	systest.Test(testRunMultiGasRefundWithoutConstraints, systest.WithArbOS(params.ArbosVersion_61)),
	systest.Test(testRunMultiGasRefundDuringDrainWithConstraints, systest.WithArbOS(params.ArbosVersion_61)),
}

// pricingStep configures the pricing pressure a drain scenario runs against.
type pricingStep func(env *systest.Env, arbOwner *precompilesgen.ArbOwner, auth *bind.TransactOpts)

// testRunMultiGasRefundWithoutConstraints exercises the legacy pricing model, where the v61 gate
// skips the refund because GasModelToUse() != GasModelMultiGasConstraints. No refund should fire.
func testRunMultiGasRefundWithoutConstraints(env *systest.Env) {
	runMultiGasRefundDrain(env, setSpeedLimit(5_000), setSpeedLimit(7_000_000))
}

// testRunMultiGasRefundDuringDrainWithConstraints runs the live refund path, which v61 reaches
// only with constraints set. A uniform-weight constraint makes no per-kind refund legitimate, so
// any drift from balance_lost == Σ(EffGasPrice × GasUsed) is a refund bug.
func testRunMultiGasRefundDuringDrainWithConstraints(env *systest.Env) {
	runMultiGasRefundDrain(env, setUniformConstraint(5_000), setUniformConstraint(7_000_000))
}

// runMultiGasRefundDrain runs a pump-and-drain scenario and asserts that the sender's balance
// delta equals Σ(EffectiveGasPrice × GasUsed). initialSetup creates the pricing pressure,
// triggerDrain releases it so the base fee crashes.
func runMultiGasRefundDrain(env *systest.Env, initialSetup, triggerDrain pricingStep) {
	// Raise the fee cap so the pump burst isn't rejected when base fee spikes.
	env.L2.Info.GasPrice = big.NewInt(100 * params.GWei)

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err, "NewArbOwner")
	ownerAuth := env.L2.TransactOpts("Owner")

	initialSetup(env, arbOwner, &ownerAuth)

	env.L2.Info.GenerateAccount("User")
	userAddr := env.L2.Info.GetAddress("User")
	hundredEther := new(big.Int).Mul(big.NewInt(params.Ether), big.NewInt(100))
	env.L2.TransferBalance("Owner", "User", hundredEther)

	startBalance := env.L2.BalanceAt(userAddr)

	sendUserTx := func(gasTipCap *big.Int) *types.Receipt {
		base := env.L2.Info.PrepareTxTo("User", &userAddr, env.L2.Info.TransferGas, common.Big0, nil)
		signed := env.L2.Info.SignTxAs("User", &types.DynamicFeeTx{
			To:        base.To(),
			Gas:       base.Gas(),
			GasTipCap: gasTipCap,
			GasFeeCap: base.GasFeeCap(),
			Value:     base.Value(),
			Nonce:     base.Nonce(),
		})
		env.L2.SendTx(signed)
		return env.L2.EnsureTxSucceeded(signed)
	}

	const pumpTxs = 100
	const measurementTxs = 10
	receipts := make([]*types.Receipt, 0, pumpTxs+measurementTxs)

	// Pump the backlog. No refund fires here.
	for range pumpTxs {
		receipts = append(receipts, sendUserTx(common.Big0))
	}

	// Release pressure. The balance check below only means something if the base fee falls
	// across the measured transactions.
	triggerDrain(env, arbOwner, &ownerAuth)

	for range measurementTxs {
		receipts = append(receipts, sendUserTx(common.Big0))
	}

	endBalance := env.L2.BalanceAt(userAddr)

	// The header base fee is set before the start tx updates the pricing state. The block after
	// the trigger is therefore priced pre-drain while the state has already fallen, and that is
	// the only block where an over-refund could appear.
	inWindow := receipts[pumpTxs].EffectiveGasPrice
	final := receipts[len(receipts)-1].EffectiveGasPrice
	env.True(inWindow.Cmp(final) > 0, "drain window not exercised: in-window %v final %v", inWindow, final)

	expectedPaid := new(big.Int)
	for _, r := range receipts {
		expectedPaid.Add(expectedPaid, new(big.Int).Mul(r.EffectiveGasPrice, new(big.Int).SetUint64(r.GasUsed)))
	}
	actualPaid := new(big.Int).Sub(startBalance, endBalance)
	env.EqualBig(expectedPaid, actualPaid, "balance delta does not match sum(effectiveGasPrice * gasUsed); over-refund %v", new(big.Int).Sub(expectedPaid, actualPaid))
}

// setSpeedLimit builds a step that moves the legacy speed limit.
func setSpeedLimit(limit uint64) pricingStep {
	return func(env *systest.Env, arbOwner *precompilesgen.ArbOwner, auth *bind.TransactOpts) {
		tx, err := arbOwner.SetSpeedLimit(auth, limit)
		env.Require(err, "SetSpeedLimit(%d)", limit)
		env.L2.EnsureTxSucceeded(tx)
	}
}

// setUniformConstraint builds a step that installs one constraint weighting every resource
// equally, so no per-kind refund is legitimate.
func setUniformConstraint(targetPerSec uint64) pricingStep {
	return func(env *systest.Env, arbOwner *precompilesgen.ArbOwner, auth *bind.TransactOpts) {
		constraint := precompilesgen.ArbMultiGasConstraintsTypesResourceConstraint{
			Resources: []precompilesgen.ArbMultiGasConstraintsTypesWeightedResource{
				{Resource: uint8(multigas.ResourceKindComputation), Weight: 1},
				{Resource: uint8(multigas.ResourceKindHistoryGrowth), Weight: 1},
				{Resource: uint8(multigas.ResourceKindStorageAccessRead), Weight: 1},
				{Resource: uint8(multigas.ResourceKindStorageAccessWrite), Weight: 1},
				{Resource: uint8(multigas.ResourceKindStorageGrowth), Weight: 1},
			},
			AdjustmentWindowSecs: 100,
			TargetPerSec:         targetPerSec,
			Backlog:              0,
		}
		tx, err := arbOwner.SetMultiGasPricingConstraints(auth,
			[]precompilesgen.ArbMultiGasConstraintsTypesResourceConstraint{constraint})
		env.Require(err, "SetMultiGasPricingConstraints(%d)", targetPerSec)
		env.L2.EnsureTxSucceeded(tx)
	}
}
