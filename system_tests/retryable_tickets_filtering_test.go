// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbtest

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	filterTypes "github.com/ethereum/go-ethereum/arbitrum/filter"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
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

// TestRetryableFilteringAutoRedeemFilteredDepth1Report verifies that the
// TxFailed code path (cascading redeem) produces a correct FilteredTxReport.
// A retryable's auto-redeem calls a filtered contract, triggering group
// rollback. The report should contain the originating submission tx hash,
// the filtered address, and valid block metadata.
func TestRetryableFilteringAutoRedeemFilteredDepth1Report(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := setupFilteredTxTestBuilder(t, ctx)
	filteringReportStack, reportAPI := SetupFilteringReport(t)
	builder.execConfig.TransactionFiltering.FilteringReportRPCClient.URL = filteringReportStack.HTTPEndpoint()
	s3Filter := setupFakeS3AddressFilter(t, builder)
	cleanup := builder.Build(t)
	defer cleanup()

	// Create accounts and grant filterer role
	builder.L2Info.GenerateAccount("Filterer")
	builder.L2Info.GenerateAccount("FundsRecipient")
	builder.L2Info.GenerateAccount("CleanBeneficiary")
	builder.L2.TransferBalance(t, "Owner", "Filterer", big.NewInt(1e18), builder.L2Info)

	ownerTxOpts := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	require.NoError(t, err)
	tx, err := arbOwner.AddTransactionFilterer(&ownerTxOpts, builder.L2Info.GetAddress("Filterer"))
	require.NoError(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)

	fundsRecipientAddr := builder.L2Info.GetAddress("FundsRecipient")
	tx, err = arbOwner.SetFilteredFundsRecipient(&ownerTxOpts, fundsRecipientAddr)
	require.NoError(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)

	cleanBeneficiary := builder.L2Info.GetAddress("CleanBeneficiary")

	// Deploy caller and filtered target contracts
	callerAddr, _ := deployAddressFilterTestContractForDelayed(t, ctx, builder)
	filteredTarget, _ := deployAddressFilterTestContractForDelayed(t, ctx, builder)

	// Set address filter on filteredTarget
	s3Filter.setFilteredAddresses(t, ctx, builder.L2.ExecNode, []common.Address{filteredTarget})

	// Build retryableFilterTestParams for submitRetryableViaL1
	delayedInbox, err := bridgegen.NewInbox(builder.L1Info.GetAddress("Inbox"), builder.L1.Client)
	require.NoError(t, err)
	delayedBridge, err := arbnode.NewDelayedBridge(builder.L1.Client, builder.L1Info.GetAddress("Bridge"), 0)
	require.NoError(t, err)

	p := &retryableFilterTestParams{
		builder:            builder,
		ctx:                ctx,
		delayedInbox:       delayedInbox,
		delayedBridge:      delayedBridge,
		filtererName:       "Filterer",
		fundsRecipientAddr: fundsRecipientAddr,
	}

	// Submit retryable A: auto-redeem calls callTarget(filteredTarget)
	callerABI, err := localgen.AddressFilterTestMetaData.GetAbi()
	require.NoError(t, err)
	retryData, err := callerABI.Pack("callTarget", filteredTarget)
	require.NoError(t, err)

	l1Receipt, ticketId := submitRetryableViaL1(t, p, "Faucet", callerAddr, common.Big0, cleanBeneficiary, cleanBeneficiary, retryData)
	l2Tx := lookupRetryableSubmissionTx(t, p, l1Receipt)
	advanceL1ForDelayed(t, ctx, builder)

	// A's auto-redeem calls callTarget(filteredTarget) → filter → group revert → halt
	waitForDelayedSequencerHaltOnHashes(t, ctx, builder, []common.Hash{ticketId}, 10*time.Second)

	// Verify report from the TxFailed/cascading redeem path
	report := reportAPI.NextReport(t)

	// Core identity: should be the originating submission tx, not the redeem
	CheckCommonReportFields(t, ctx, builder, report, l2Tx)
	checkDelayedReportFields(t, report)
	// Position 1: the originating retryable submission tx is at position 1 (after internal start-block tx at 0)
	require.Equal(t, uint64(1), report.PositionInBlock, "positionInBlock should reflect the originating user tx position, not the redeem")

	// Filtered addresses: should contain filteredTarget (the contract the redeem called)
	require.NotEmpty(t, report.FilteredAddresses)
	foundTarget := false
	for _, addr := range report.FilteredAddresses {
		if addr.Address == filteredTarget && addr.Reason == filterTypes.ReasonCallTarget {
			foundTarget = true
			break
		}
	}
	require.True(t, foundTarget, "report should contain the filtered target address with reason %s", filterTypes.ReasonCallTarget)
}
