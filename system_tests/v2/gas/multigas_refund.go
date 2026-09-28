// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gas

import (
	"math/big"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
)

var multiGasRefundTests = []systest.Scenario{
	systest.Test(testRunMultiGasRefundArbOS60Refunds, systest.WithArbOS(params.ArbosVersion_60)),
	systest.Test(testRunMultiGasRefundArbOS61DoesNotRefund, systest.WithArbOS(params.ArbosVersion_61)),
}

// On a legacy-priced chain with no multi-gas constraints, ArbOS 60 pays a
// multi-gas refund whenever the base fee falls: the transaction is charged at
// the header base fee, but the refund is priced at the state base fee, which
// the start-of-block internal tx has already advanced to the next block's
// value. ArbOS 61 pays that refund only when multi-gas constraints are
// configured, so it never fires here.
//
// Both behaviors are consensus rules of live chains. A node that skipped the
// ArbOS 60 refund, or paid it at ArbOS 61, would diverge from them.
func testRunMultiGasRefundArbOS60Refunds(env *systest.Env) {
	refund, expectedRefund := runMultiGasRefundWithoutConstraints(env)
	env.True(expectedRefund.Sign() > 0, "scenario must produce a refund")
	env.EqualBig(expectedRefund, refund, "refund %v, want %v", refund, expectedRefund)
}

func testRunMultiGasRefundArbOS61DoesNotRefund(env *systest.Env) {
	refund, expectedRefund := runMultiGasRefundWithoutConstraints(env)
	env.True(expectedRefund.Sign() > 0, "scenario must produce a refund at ArbOS 60")
	env.Zero(refund.Sign(), "unexpected refund %v", refund)
}

// runMultiGasRefundWithoutConstraints raises the base fee, sends a transfer in
// the first block that carries the raised fee, and returns the refund the
// sender received alongside the refund ArbOS 60 pays in that block.
func runMultiGasRefundWithoutConstraints(env *systest.Env) (refund *big.Int, expectedRefund *big.Int) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err, "NewArbOwner")
	ownerAuth := env.L2.TransactOpts("Owner")

	// The refund is paid by the network fee account, which must be able to cover it.
	feeAccount := networkFeeAccount(env)
	fundTx := env.L2.Info.PrepareTxTo("Owner", &feeAccount, env.L2.Info.TransferGas, big.NewInt(params.Ether), nil)
	env.L2.SendTx(fundTx)
	env.L2.EnsureTxSucceeded(fundTx)

	env.L2.Info.GenerateAccount("User")
	userAddr := env.L2.Info.GetAddress("User")
	env.L2.TransferBalance("Owner", "User", big.NewInt(params.Ether))

	// Raise the base fee. The next block's header carries the raised value, while
	// the block's internal tx drops the state base fee back to the minimum.
	raisedBaseFee := arbmath.BigMulByUint(chainBaseFee(env), 2)
	tx, err := arbOwner.SetL2BaseFee(&ownerAuth, raisedBaseFee)
	env.Require(err, "SetL2BaseFee")
	env.L2.EnsureTxSucceeded(tx)

	// A zero tip makes the sender pay exactly the header base fee per gas.
	balanceBefore := env.L2.BalanceAt(userAddr)
	template := env.L2.Info.PrepareTxTo("User", &userAddr, env.L2.Info.TransferGas, nil, nil)
	userTx := env.L2.Info.SignTxAs("User", &types.DynamicFeeTx{
		To:        template.To(),
		Gas:       template.Gas(),
		GasTipCap: big.NewInt(0),
		GasFeeCap: arbmath.BigMulByUint(raisedBaseFee, 2),
		Value:     template.Value(),
		Nonce:     template.Nonce(),
	})
	receipt := env.L2.SendWaitTestTransactions([]*types.Transaction{userTx})[0]
	balanceAfter := env.L2.BalanceAt(userAddr)

	headerBaseFee := env.L2.HeaderByNumber(receipt.BlockNumber).BaseFee
	env.EqualBig(raisedBaseFee, headerBaseFee, "the transfer must land in the first block after the base fee was raised")
	env.EqualBig(headerBaseFee, receipt.EffectiveGasPrice, "the sender must be charged at the header base fee")

	// The state base fee during the transfer is what the following block's
	// header carries.
	env.L2.AdvanceBlocks(1)
	stateBaseFee := env.L2.HeaderByNumber(arbmath.BigAddByUint(receipt.BlockNumber, 1)).BaseFee
	env.True(stateBaseFee.Cmp(headerBaseFee) < 0, "the state base fee must be below the header base fee")

	charged := arbmath.BigMulByUint(headerBaseFee, receipt.GasUsed)
	paid := arbmath.BigSub(balanceBefore, balanceAfter)
	refund = arbmath.BigSub(charged, paid)
	expectedRefund = arbmath.BigMulByUint(arbmath.BigSub(headerBaseFee, stateBaseFee), receipt.GasUsed)
	return refund, expectedRefund
}
