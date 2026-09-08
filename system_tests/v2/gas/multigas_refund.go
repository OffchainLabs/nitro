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

// testRunMultiGasRefundWithoutConstraints exercises the legacy pricing model. The v61
// workaround (skip refund when GasModelToUse() != GasModelMultiGasConstraints) prevents the
// bug; this scenario verifies that.
func testRunMultiGasRefundWithoutConstraints(env *systest.Env) {
	runMultiGasRefundDrain(env, setSpeedLimit(5_000), setSpeedLimit(7_000_000))
}

// testRunMultiGasRefundDuringDrainWithConstraints exercises the root cause the v61 workaround
// does not address: in MultiDimensionalPriceForRefund the SingleDim per-kind fee is overridden
// with BaseFeeWei() (post-update), while EndTxHook's totalCost uses header.BaseFee
// (pre-update). With a uniform-weight constraint there is no legitimate per-kind refund, so any
// drift from balance_lost == Σ(EffGasPrice × GasUsed) is the SingleDim bug.
func testRunMultiGasRefundDuringDrainWithConstraints(env *systest.Env) {
	runMultiGasRefundDrain(env, setUniformConstraint(5_000), setUniformConstraint(7_000_000))
}

// runMultiGasRefundDrain runs a pump-and-drain scenario and asserts that the sender's balance
// delta equals Σ(EffectiveGasPrice × GasUsed). initialSetup creates the pricing pressure,
// triggerDrain releases it so the next block's base fee crashes.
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

	// Release pressure. The next block's internal tx drains the backlog and BaseFeeWei()
	// crashes, while header.BaseFee still holds the pumped value — opening the drain window
	// where the bug fires.
	triggerDrain(env, arbOwner, &ownerAuth)

	for range measurementTxs {
		receipts = append(receipts, sendUserTx(common.Big0))
	}

	endBalance := env.L2.BalanceAt(userAddr)

	// Confirm a drain actually happened; otherwise the bug can't reproduce.
	peak := receipts[0].EffectiveGasPrice
	for _, r := range receipts {
		if r.EffectiveGasPrice.Cmp(peak) > 0 {
			peak = r.EffectiveGasPrice
		}
	}
	final := receipts[len(receipts)-1].EffectiveGasPrice
	env.True(peak.Cmp(final) > 0, "base fee did not fall during the run; bug cannot reproduce: peak %v final %v", peak, final)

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
