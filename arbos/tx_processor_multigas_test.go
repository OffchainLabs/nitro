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
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/l2pricing"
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
