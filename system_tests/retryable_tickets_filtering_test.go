// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbtest

import (
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// submitRetryableNoAutoRedeem submits a retryable ticket via the L1 delayed inbox
// with gasLimit=0 so no auto-redeem is scheduled. The ticket survives for later
// manual redemption. Returns the L1 receipt and the L2 submission tx hash (ticketId).
func submitRetryableNoAutoRedeem(
	t *testing.T,
	p *retryableFilterTestParams,
	l1Sender string,
	destAddr common.Address,
	callValue *big.Int,
	beneficiary common.Address,
	feeRefundAddr common.Address,
	data []byte,
) (*types.Receipt, common.Hash) {
	t.Helper()
	zeroGasLimit := big.NewInt(0)
	return submitRetryableViaL1WithGasLimit(t, p, l1Sender, destAddr, callValue, beneficiary, feeRefundAddr, data, zeroGasLimit)
}

// processRetryableSubmission advances L1 and waits for the retryable submission
// to be processed on L2. Verifies the submission receipt has the expected status.
func processRetryableSubmission(
	t *testing.T,
	p *retryableFilterTestParams,
	ticketId common.Hash,
	expectedStatus uint64,
) {
	t.Helper()
	advanceL1ForDelayed(t, p.ctx, p.builder)
	receipt, err := WaitForTx(p.ctx, p.builder.L2.Client, ticketId, time.Second*10)
	require.NoError(t, err)
	require.Equal(t, expectedStatus, receipt.Status,
		"retryable submission status mismatch for ticket %s", ticketId.Hex())
}
