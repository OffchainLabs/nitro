// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/util/arbmath"
)

// On a legacy-priced chain with no multi-gas constraints, ArbOS 60 pays a
// multi-gas refund whenever the base fee falls: the transaction is charged at
// the header base fee, but the refund is priced at the state base fee, which
// the start-of-block internal tx has already advanced to the next block's
// value. ArbOS 61 pays that refund only when multi-gas constraints are
// configured, so it never fires here.
//
// Both behaviors are consensus rules of live chains. A node that skipped the
// ArbOS 60 refund, or paid it at ArbOS 61, would diverge from them.
func TestMultiGasRefundWithoutConstraints(t *testing.T) {
	t.Run("ArbOS60Refunds", func(t *testing.T) {
		refund, expectedRefund := runMultiGasRefundWithoutConstraints(t, params.ArbosVersion_60)
		require.Positive(t, expectedRefund.Sign(), "scenario must produce a refund")
		require.Zero(t, refund.Cmp(expectedRefund), "refund %v, want %v", refund, expectedRefund)
	})
	t.Run("ArbOS61DoesNotRefund", func(t *testing.T) {
		refund, expectedRefund := runMultiGasRefundWithoutConstraints(t, params.ArbosVersion_61)
		require.Positive(t, expectedRefund.Sign(), "scenario must produce a refund at ArbOS 60")
		require.Zero(t, refund.Sign(), "unexpected refund %v", refund)
	})
}

// runMultiGasRefundWithoutConstraints raises the base fee, sends a transfer in
// the first block that carries the raised fee, and returns the refund the
// sender received alongside the refund ArbOS 60 pays in that block.
func runMultiGasRefundWithoutConstraints(t *testing.T, arbosVersion uint64) (refund *big.Int, expectedRefund *big.Int) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).
		DefaultConfig(t, false).
		WithArbOSVersion(arbosVersion)
	cleanup := builder.Build(t)
	defer cleanup()

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	require.NoError(t, err)
	arbOwnerPublic, err := precompilesgen.NewArbOwnerPublic(types.ArbOwnerPublicAddress, builder.L2.Client)
	require.NoError(t, err)
	ownerAuth := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	callOpts := &bind.CallOpts{Context: ctx}

	// The refund is paid by the network fee account, which must be able to cover it.
	networkFeeAccount, err := arbOwnerPublic.GetNetworkFeeAccount(callOpts)
	require.NoError(t, err)
	builder.L2.TransferBalanceTo(t, "Owner", networkFeeAccount, big.NewInt(params.Ether), builder.L2Info)

	builder.L2Info.GenerateAccount("User")
	userAddr := builder.L2Info.GetAddress("User")
	builder.L2.TransferBalance(t, "Owner", "User", big.NewInt(params.Ether), builder.L2Info)

	// Raise the base fee. The next block's header carries the raised value, while
	// the block's internal tx drops the state base fee back to the minimum.
	baseFee := builder.L2.GetBaseFee(t)
	raisedBaseFee := arbmath.BigMulByUint(baseFee, 2)
	tx, err := arbOwner.SetL2BaseFee(&ownerAuth, raisedBaseFee)
	require.NoError(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)

	// A zero tip makes the sender pay exactly the header base fee per gas.
	balanceBefore := builder.L2.GetBalance(t, userAddr)
	template := builder.L2Info.PrepareTxTo("User", &userAddr, builder.L2Info.TransferGas, nil, nil)
	userTx := builder.L2Info.SignTxAs("User", &types.DynamicFeeTx{
		To:        template.To(),
		Gas:       template.Gas(),
		GasTipCap: big.NewInt(0),
		GasFeeCap: arbmath.BigMulByUint(raisedBaseFee, 2),
		Value:     template.Value(),
		Nonce:     template.Nonce(),
	})
	receipt := builder.L2.SendWaitTestTransactions(t, []*types.Transaction{userTx})[0]
	balanceAfter := builder.L2.GetBalance(t, userAddr)

	headerBaseFee := builder.L2.GetBaseFeeAt(t, receipt.BlockNumber)
	require.Zero(t, headerBaseFee.Cmp(raisedBaseFee), "the transfer must land in the first block after the base fee was raised")
	require.Zero(t, receipt.EffectiveGasPrice.Cmp(headerBaseFee), "the sender must be charged at the header base fee")

	// The state base fee during the transfer is what the following block's
	// header carries.
	builder.L2.AdvanceBlocks(t, 1, builder.L2Info)
	stateBaseFee := builder.L2.GetBaseFeeAt(t, arbmath.BigAddByUint(receipt.BlockNumber, 1))
	require.Negative(t, stateBaseFee.Cmp(headerBaseFee), "the state base fee must be below the header base fee")

	charged := arbmath.BigMulByUint(headerBaseFee, receipt.GasUsed)
	paid := arbmath.BigSub(balanceBefore, balanceAfter)
	refund = arbmath.BigSub(charged, paid)
	expectedRefund = arbmath.BigMulByUint(arbmath.BigSub(headerBaseFee, stateBaseFee), receipt.GasUsed)
	return refund, expectedRefund
}
