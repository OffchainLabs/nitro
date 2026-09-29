// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/util/arbmath"
)

func newMockEVMForTestingWithBaseFee(baseFee *big.Int) *vm.EVM {
	chainConfig := chaininfo.ArbitrumDevTestChainConfig()
	_, statedb := arbosState.NewArbosMemoryBackedArbOSStateWithConfig(chainConfig)

	context := vm.BlockContext{
		BaseFee: baseFee,
	}
	evm := vm.NewEVM(context, statedb, chainConfig, vm.Config{})
	return evm
}

// The ArbOS 60 multi-gas refund pays back the gas priced at the block base fee
// minus the same gas priced at the state base fee, which the start-of-block
// internal tx has already advanced to the next block's value.
func TestEndTxHookMultiGasRefundArbOS60(t *testing.T) {
	const gasLimit uint64 = 1_000_000
	from := common.HexToAddress("0x1234")
	blockBaseFee := big.NewInt(2 * l2pricing.InitialBaseFeeWei)
	stateBaseFee := big.NewInt(l2pricing.InitialBaseFeeWei)

	testCases := []struct {
		name                string
		arbosVersion        uint64
		gasLeft             uint64
		gasUsedBeforeRefund uint64
		gasRefund           uint64
		unattributedGas     uint64
		expectedTotal       uint64
	}{
		{
			name:                "no evm refund",
			arbosVersion:        params.ArbosVersion_60,
			gasLeft:             0,
			gasUsedBeforeRefund: gasLimit,
			expectedTotal:       gasLimit,
		},
		{
			name:                "evm refund",
			arbosVersion:        params.ArbosVersion_60,
			gasLeft:             100_000,
			gasUsedBeforeRefund: gasLimit,
			gasRefund:           100_000,
			expectedTotal:       gasLimit,
		},
		{
			name:                "calldata floor",
			arbosVersion:        params.ArbosVersion_60,
			gasLeft:             gasLimit - 500_000,
			gasUsedBeforeRefund: 550_000,
			gasRefund:           100_000,
			expectedTotal:       600_000,
		},
		{
			name:                "unattributed stylus gas",
			arbosVersion:        params.ArbosVersion_60,
			gasLeft:             0,
			gasUsedBeforeRefund: gasLimit,
			unattributedGas:     200_000,
			expectedTotal:       gasLimit - 200_000,
		},
		{
			name:                "no refund at ArbOS 61",
			arbosVersion:        params.ArbosVersion_61,
			gasLeft:             0,
			gasUsedBeforeRefund: gasLimit,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			evm := newMockEVMForTestingWithBaseFee(blockBaseFee)
			msg := &core.Message{
				TxRunContext: core.NewMessageReplayContext(),
				From:         from,
				GasLimit:     gasLimit,
				GasPrice:     uint256.NewInt(0),
				GasFeeCap:    uint256.NewInt(1),
				GasTipCap:    uint256.NewInt(0),
			}
			txProcessor := NewTxProcessor(evm, msg)
			txProcessor.PosterFee = big.NewInt(0)
			pricing := txProcessor.state.L2PricingState()
			pricing.ArbosVersion = tc.arbosVersion
			require.NoError(t, pricing.SetBaseFeeWei(stateBaseFee))

			txProcessor.stylusCallDepth = 1
			txProcessor.RecordMultiGasUnattributedGas(tc.unattributedGas)
			txProcessor.stylusCallDepth = 2
			txProcessor.RecordMultiGasUnattributedGas(999_999)
			txProcessor.stylusCallDepth = 0

			require.True(t, evm.StateDB.GetBalance(from).IsZero())
			txProcessor.EndTxHook(tc.gasLeft, tc.gasUsedBeforeRefund, tc.gasRefund, true)

			gasUsed := gasLimit - tc.gasLeft
			expectedRefund := new(big.Int).Sub(
				arbmath.BigMulByUint(blockBaseFee, gasUsed),
				arbmath.BigMulByUint(stateBaseFee, tc.expectedTotal),
			)
			if tc.arbosVersion != params.ArbosVersion_60 {
				expectedRefund = common.Big0
			}
			require.Equal(t, expectedRefund.String(), evm.StateDB.GetBalance(from).ToBig().String())
		})
	}
}

// A retryable redeem pays the ArbOS 60 multi-gas refund out of the network fee
// account, to RefundTo up to what is left of MaxRefund after the gas charge, and
// the remainder to From. Gas estimation prices the redeem at a GasFeeCap that
// differs from the block base fee and gets no refund.
func TestEndTxHookMultiGasRefundRetryableTxArbOS60(t *testing.T) {
	const gasLimit uint64 = 1_000_000
	from := common.HexToAddress("0x1111")
	refundTo := common.HexToAddress("0x2222")
	blockBaseFee := big.NewInt(2 * l2pricing.InitialBaseFeeWei)
	stateBaseFee := big.NewInt(l2pricing.InitialBaseFeeWei)
	singleGasCost := arbmath.BigMulByUint(blockBaseFee, gasLimit)
	fullRefund := arbmath.BigMulByUint(arbmath.BigSub(blockBaseFee, stateBaseFee), gasLimit)
	halfRefund := arbmath.BigDivByUint(fullRefund, 2)

	testCases := []struct {
		name             string
		arbosVersion     uint64
		runCtx           *core.MessageRunContext
		gasFeeCap        *big.Int
		maxRefund        *big.Int
		expectedRefundTo *big.Int
		expectedFrom     *big.Int
	}{
		{
			name:             "refund within max refund",
			arbosVersion:     params.ArbosVersion_60,
			runCtx:           core.NewMessageReplayContext(),
			gasFeeCap:        blockBaseFee,
			maxRefund:        arbmath.BigAdd(singleGasCost, fullRefund),
			expectedRefundTo: fullRefund,
			expectedFrom:     common.Big0,
		},
		{
			name:             "refund exceeding max refund goes to from",
			arbosVersion:     params.ArbosVersion_60,
			runCtx:           core.NewMessageReplayContext(),
			gasFeeCap:        blockBaseFee,
			maxRefund:        arbmath.BigAdd(singleGasCost, halfRefund),
			expectedRefundTo: halfRefund,
			expectedFrom:     halfRefund,
		},
		{
			name:             "no refund during gas estimation",
			arbosVersion:     params.ArbosVersion_60,
			runCtx:           core.NewMessageGasEstimationContext(),
			gasFeeCap:        arbmath.BigMulByUint(blockBaseFee, 2),
			maxRefund:        arbmath.BigMulByUint(singleGasCost, 10),
			expectedRefundTo: common.Big0,
			expectedFrom:     common.Big0,
		},
		{
			name:             "no refund at ArbOS 61",
			arbosVersion:     params.ArbosVersion_61,
			runCtx:           core.NewMessageReplayContext(),
			gasFeeCap:        blockBaseFee,
			maxRefund:        arbmath.BigAdd(singleGasCost, fullRefund),
			expectedRefundTo: common.Big0,
			expectedFrom:     common.Big0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			evm := newMockEVMForTestingWithBaseFee(blockBaseFee)
			inner := &types.ArbitrumRetryTx{
				From:                from,
				RefundTo:            refundTo,
				GasFeeCap:           tc.gasFeeCap,
				SubmissionFeeRefund: big.NewInt(0),
				MaxRefund:           tc.maxRefund,
				Value:               big.NewInt(0),
				TicketId:            common.HexToHash("0x01"),
			}
			msg := &core.Message{
				TxRunContext: tc.runCtx,
				Tx:           types.NewTx(inner),
				From:         from,
				GasLimit:     gasLimit,
				GasPrice:     uint256.NewInt(0),
				GasFeeCap:    uint256.MustFromBig(tc.gasFeeCap),
				GasTipCap:    uint256.NewInt(0),
			}
			txProcessor := NewTxProcessor(evm, msg)
			txProcessor.PosterFee = big.NewInt(0)
			pricing := txProcessor.state.L2PricingState()
			pricing.ArbosVersion = tc.arbosVersion
			require.NoError(t, pricing.SetBaseFeeWei(stateBaseFee))

			networkFeeAccount, err := txProcessor.state.NetworkFeeAccount()
			require.NoError(t, err)
			util.MintBalance(&networkFeeAccount, arbmath.BigMulByUint(fullRefund, 2), evm, util.TracingAfterEVM, tracing.BalanceIncreaseNetworkFee)

			require.True(t, evm.StateDB.GetBalance(from).IsZero())
			require.True(t, evm.StateDB.GetBalance(refundTo).IsZero())
			txProcessor.EndTxHook(0, gasLimit, 0, true)

			require.Equal(t, tc.expectedRefundTo.String(), evm.StateDB.GetBalance(refundTo).ToBig().String(), "RefundTo balance")
			require.Equal(t, tc.expectedFrom.String(), evm.StateDB.GetBalance(from).ToBig().String(), "From balance")
		})
	}
}
