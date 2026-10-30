// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	filterTypes "github.com/ethereum/go-ethereum/arbitrum/filter"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbos"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbos/l2pricing"
	filteringreportapi "github.com/offchainlabs/nitro/cmd/filtering-report/api"
	"github.com/offchainlabs/nitro/cmd/filtering-report/forwarder"
	"github.com/offchainlabs/nitro/cmd/filtering-report/signer/signertest"
	"github.com/offchainlabs/nitro/cmd/genericconf"
	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/execution/gethexec/eventfilter"
	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/sqsclient"
)

// CheckCommonReportFields asserts FilteredTxReport fields common to every reporter (prechecker, delayed sequencer, regular sequencer).
func CheckCommonReportFields(t *testing.T, ctx context.Context, builder *NodeBuilder, report *addressfilter.FilteredTxReport, tx *types.Transaction) {
	t.Helper()
	require.NotEmpty(t, report.TxHash, "report must have tx hash")
	require.NotEmpty(t, report.ID, "report ID must be set")
	parsedID, err := uuid.Parse(report.ID)
	require.NoError(t, err, "report ID must be a valid UUID")
	require.Equal(t, uuid.Version(7), parsedID.Version(), "report ID must be a UUID v7")
	require.NotEmpty(t, report.TxRLP, "txRLP must be set")
	require.NotEmpty(t, report.FilteredAddresses, "report must contain at least one filtered address")
	require.Equal(t, builder.chainConfig.ChainID.Uint64(), report.ChainID, "chainID")
	require.NotZero(t, report.BlockNumber, "block number shouldn't be genesis")
	require.False(t, report.FilteredAt.IsZero(), "filteredAt must be populated")
	require.WithinDuration(t, time.Now().UTC(), report.FilteredAt, 5*time.Minute, "filteredAt must be recent")

	// MarshalBinary writes the raw EIP-2718 envelope (type byte + payload) but
	// types.Transaction.UnmarshalBinary doesn't enable Arbitrum-aware parsing.
	// Re-wrap the bytes as an RLP byte-string so DecodeRLP (which does enable it)
	// can decode Arbitrum tx types like ArbitrumSubmitRetryableTx.
	encoded, err := rlp.EncodeToBytes(report.TxRLP)
	require.NoError(t, err, "wrapping TxRLP for RLP decode")
	var decoded types.Transaction
	require.NoError(t, rlp.DecodeBytes(encoded, &decoded), "TxRLP should decode to a transaction")
	require.Equal(t, decoded.Hash(), report.TxHash, "decoded txRLP hash should match txHash field")

	if tx != nil {
		require.Equal(t, tx.Hash(), report.TxHash, "reported tx hash should match actual tx hash")
		require.Equal(t, tx.Hash(), decoded.Hash(), "decoded tx hash should match actual tx hash")
	}

	parentBlock, err := builder.L2.Client.BlockByNumber(ctx, big.NewInt(int64(report.BlockNumber-1))) // #nosec G115
	require.NoError(t, err)
	require.Equal(t, parentBlock.Hash(), report.ParentBlockHash, "parent block hash should match hash of block N-1")
}

// checkDelayedReportFields asserts FilteredTxReport fields specific to delayed messages.
func checkDelayedReportFields(t *testing.T, report *addressfilter.FilteredTxReport) {
	t.Helper()
	require.True(t, report.IsDelayed)
	require.NotNil(t, report.DelayedReportData, "delayed report data should be set")
	require.NotEqual(t, common.Hash{}, report.DelayedReportData.InboxRequestId,
		"InboxRequestId should be populated")
}

func sendDelayedTx(t *testing.T, ctx context.Context, builder *NodeBuilder, tx *types.Transaction) (common.Hash, uint64) {
	t.Helper()
	delayedInbox, err := bridgegen.NewInbox(builder.L1Info.GetAddress("Inbox"), builder.L1.Client)
	Require(t, err)

	txbytes, err := tx.MarshalBinary()
	Require(t, err)
	txwrapped := append([]byte{arbos.L2MessageKind_SignedTx}, txbytes...)

	l1opts := builder.L1Info.GetDefaultTransactOpts("User", ctx)
	l1tx, err := delayedInbox.SendL2Message(&l1opts, txwrapped)
	Require(t, err)
	l1Receipt, err := builder.L1.EnsureTxSucceeded(l1tx)
	Require(t, err)

	return tx.Hash(), l1Receipt.BlockNumber.Uint64()
}

func advanceL1To(t *testing.T, ctx context.Context, builder *NodeBuilder, targetHead uint64) {
	t.Helper()
	head, err := builder.L1.Client.BlockNumber(ctx)
	Require(t, err)
	if head >= targetHead {
		return
	}
	AdvanceL1(t, ctx, builder.L1.Client, builder.L1Info, int(targetHead-head)) // #nosec G115
}

// advanceL1ForDelayed advances L1 blocks so the delayed sequencer picks up pending messages.
// Callers should use their own wait mechanism (WaitForTx, waitForDelayedSequencerHaltOnHashes, etc.)
// rather than relying on a sleep.
func advanceL1ForDelayed(t *testing.T, ctx context.Context, builder *NodeBuilder) {
	t.Helper()
	AdvanceL1(t, ctx, builder.L1.Client, builder.L1Info, 30)
}

// waitSignalBackstop bounds how long a missed signal delays a wait.
const waitSignalBackstop = time.Second

// waitForFilteredTxState waits until check accepts the exec node's halt state.
func waitForFilteredTxState(
	t *testing.T,
	ctx context.Context,
	builder *NodeBuilder,
	desc string,
	timeout time.Duration,
	check func(hashes []common.Hash, waiting bool) bool,
) {
	t.Helper()
	if builder.L2.ConsensusNode.DelayedSequencer == nil {
		t.Fatal("DelayedSequencer is nil")
	}
	changed, unsubscribe := builder.L2.ExecNode.SubscribeWaitingForFilteredTx(t)
	defer unsubscribe()

	pollUntilNotified(t, ctx, timeout, waitSignalBackstop, desc, changed, func() error {
		hashes, waiting := builder.L2.ExecNode.WaitingForFilteredTx(t)
		if check(hashes, waiting) {
			return nil
		}
		return fmt.Errorf("hashes=%v waiting=%v", hashes, waiting)
	})
}

// waitForDelayedSequencerFinalizedBlock waits until the sequencer waits on parentChainBlock.
func waitForDelayedSequencerFinalizedBlock(
	t *testing.T,
	ctx context.Context,
	builder *NodeBuilder,
	parentChainBlock uint64,
	desc string,
	timeout time.Duration,
) {
	t.Helper()
	seq := builder.L2.ConsensusNode.DelayedSequencer
	if seq == nil {
		t.Fatal("DelayedSequencer is nil")
	}
	changed, unsubscribe := seq.SubscribeWaitingForFinalizedBlock(t)
	defer unsubscribe()

	pollUntilNotified(t, ctx, timeout, waitSignalBackstop, desc, changed, func() error {
		got, waiting := seq.WaitingForFinalizedBlock(t)
		if waiting && got == parentChainBlock {
			return nil
		}
		return fmt.Errorf("block=%d waiting=%v, want %d", got, waiting, parentChainBlock)
	})
}

// waitForDelayedSequencerHaltOnHashes waits until the delayed sequencer is halted on exactly the given hashes.
func waitForDelayedSequencerHaltOnHashes(t *testing.T, ctx context.Context, builder *NodeBuilder, expectedHashes []common.Hash, timeout time.Duration) {
	t.Helper()
	expectedSet := make(map[common.Hash]struct{}, len(expectedHashes))
	for _, h := range expectedHashes {
		expectedSet[h] = struct{}{}
	}
	desc := fmt.Sprintf("delayed sequencer to halt on %v", expectedHashes)
	waitForFilteredTxState(t, ctx, builder, desc, timeout, func(hashes []common.Hash, waiting bool) bool {
		if !waiting || len(hashes) != len(expectedHashes) {
			return false
		}
		for _, h := range hashes {
			if _, ok := expectedSet[h]; !ok {
				return false
			}
		}
		return true
	})
}

// waitForDelayedSequencerResume waits until the delayed sequencer is no longer halted.
func waitForDelayedSequencerResume(t *testing.T, ctx context.Context, builder *NodeBuilder, timeout time.Duration) {
	t.Helper()
	waitForFilteredTxState(t, ctx, builder, "delayed sequencer to resume", timeout,
		func(_ []common.Hash, waiting bool) bool { return !waiting })
}

func SetupFilteringReport(t *testing.T) (*node.Node, *forwarder.MockExternalEndpoint) {
	t.Helper()

	queueClient := &sqsclient.MockQueueClient{}
	signingPair := signertest.NewSigningPair(t)
	externalEndpoint := forwarder.NewMockExternalEndpoint(t, signingPair.Verifier)

	stack := filteringreportapi.NewTestStack(t, queueClient, &genericconf.HTTPClientConfigDefault, signingPair.Signer)

	fwd := forwarder.NewTestForwarder(t, queueClient, nil, externalEndpoint.URL(), signingPair.Signer)
	fwd.Start(t.Context())
	t.Cleanup(func() { fwd.StopAndWait() })

	return stack, externalEndpoint
}

// addTxHashToOnChainFilter adds a tx hash to the onchain filter via the precompile.
func addTxHashToOnChainFilter(t *testing.T, ctx context.Context, builder *NodeBuilder, txHash common.Hash, filtererName string) {
	t.Helper()

	filtererTxOpts := builder.L2Info.GetDefaultTransactOpts(filtererName, ctx)

	arbFilteredTxs, err := precompilesgen.NewArbFilteredTransactionsManager(
		types.ArbFilteredTransactionsManagerAddress,
		builder.L2.Client,
	)
	require.NoError(t, err)

	tx, err := arbFilteredTxs.AddFilteredTransaction(&filtererTxOpts, txHash)
	require.NoError(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)
}

// verifyCascadingRedeemFiltered verifies the checkpoint-and-revert behavior for
// a cascading redeem filter. The delayed sequencer halts because the auto-redeem
// touched a filtered address. After the operator adds the tx hash to the onchain
// filter, the submission re-processes as filtered (no auto-redeem). Asserts:
//  1. Delayed sequencer halts on the ticketId hash.
//  2. After onchain filter entry, sequencer resumes.
//  3. Submission receipt has failed status (retryable created with redirected beneficiary, auto-redeem skipped).
//  4. Retryable ticket exists with the expected beneficiary.
//  5. No ArbitrumRetryTx in the submission block.
func verifyCascadingRedeemFiltered(t *testing.T, ctx context.Context, builder *NodeBuilder, ticketId common.Hash, filtererName string, expectedBeneficiary common.Address) *types.Receipt {
	t.Helper()

	waitForDelayedSequencerHaltOnHashes(t, ctx, builder, []common.Hash{ticketId}, 10*time.Second)
	addTxHashToOnChainFilter(t, ctx, builder, ticketId, filtererName)
	waitForDelayedSequencerResume(t, ctx, builder, 10*time.Second)
	advanceL1ForDelayed(t, ctx, builder)

	submissionReceipt, err := WaitForTx(ctx, builder.L2.Client, ticketId, time.Second*10)
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusFailed, submissionReceipt.Status)

	arbRetryable, err := precompilesgen.NewArbRetryableTx(common.HexToAddress("6e"), builder.L2.Client)
	Require(t, err)
	_, err = arbRetryable.GetTimeout(&bind.CallOpts{}, ticketId)
	require.NoError(t, err, "retryable ticket should still exist")

	beneficiary, err := arbRetryable.GetBeneficiary(&bind.CallOpts{}, ticketId)
	require.NoError(t, err)
	require.Equal(t, expectedBeneficiary, beneficiary, "beneficiary should be redirected to filteredFundsRecipient")

	block, err := builder.L2.Client.BlockByNumber(ctx, submissionReceipt.BlockNumber)
	Require(t, err)
	redeemCount := 0
	for _, btx := range block.Transactions() {
		if btx.Type() == types.ArbitrumRetryTxType {
			redeemCount++
		}
	}
	require.Equal(t, 0, redeemCount, "no redeem should exist - submission was filtered on retry")

	blockNumber := rpc.BlockNumber(submissionReceipt.BlockNumber.Int64())
	receipts, err := builder.L2.Client.BlockReceipts(ctx, rpc.BlockNumberOrHash{BlockNumber: &blockNumber})
	Require(t, err)
	redeemCount = 0
	var gasFromReceipts uint64
	for _, receipt := range receipts {
		if receipt.Type == types.ArbitrumRetryTxType {
			redeemCount++
		}
		gasFromReceipts += receipt.GasUsed
	}
	require.Equal(t, 0, redeemCount, "no receipt for redeem should exist")

	blockGas := block.GasUsed()
	require.Equal(t, blockGas, gasFromReceipts, "gas from receipts doesn't match gas used in the block")
	return submissionReceipt
}

func getDelayedCount(t *testing.T, node *arbnode.Node) uint64 {
	t.Helper()
	count, err := node.InboxTracker.GetDelayedCount()
	require.NoError(t, err)
	return count
}

// setupFilteredTxTestBuilder creates a NodeBuilder configured for delayed message filtering tests.
func setupFilteredTxTestBuilder(t *testing.T, ctx context.Context) *NodeBuilder {
	t.Helper()

	// Enable transaction filtering at genesis
	arbOSInit := &params.ArbOSInit{
		TransactionFilteringEnabled: true,
	}

	builder := NewNodeBuilder(ctx).
		DefaultConfig(t, true). // Need L1 for delayed messages
		WithArbOSVersion(params.ArbosVersion_60).
		WithArbOSInit(arbOSInit)

	builder.isSequencer = true
	builder.nodeConfig.DelayedSequencer.Enable = true
	builder.nodeConfig.DelayedSequencer.FinalizeDistance = 1

	return builder
}

// TestDelayedMessageFilterHalting verifies that the sequencer halts on a filtered delayed message.
func TestDelayedMessageFilterHalting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := setupFilteredTxTestBuilder(t, ctx)
	filteringReportStack, reportAPI := SetupFilteringReport(t)
	builder.execConfig.TransactionFiltering.FilteringReportRPCClient.URL = filteringReportStack.HTTPEndpoint()
	s3Filter := setupFakeS3AddressFilter(t, builder)
	cleanup := builder.Build(t)
	defer cleanup()

	// Create accounts
	builder.L2Info.GenerateAccount("FilteredUser")
	builder.L2Info.GenerateAccount("Sender")
	builder.L2.TransferBalance(t, "Owner", "Sender", big.NewInt(1e18), builder.L2Info)

	filteredAddr := builder.L2Info.GetAddress("FilteredUser")

	// Get initial balance
	initialBalance, err := builder.L2.Client.BalanceAt(ctx, filteredAddr, nil)
	require.NoError(t, err)

	// Set up address filter to block FilteredUser
	s3Filter.setFilteredAddresses(t, ctx, builder.L2.ExecNode, []common.Address{filteredAddr})

	// Prepare and send delayed tx TO filtered address
	delayedTx := builder.L2Info.PrepareTx("Sender", "FilteredUser", builder.L2Info.TransferGas, big.NewInt(1e12), nil)
	txHash, _ := sendDelayedTx(t, ctx, builder, delayedTx)

	// Advance L1 to trigger delayed message processing
	advanceL1ForDelayed(t, ctx, builder)

	// Verify sequencer is halted on this tx
	waitForDelayedSequencerHaltOnHashes(t, ctx, builder, []common.Hash{txHash}, 10*time.Second)

	// Verify balance did NOT change (block not created)
	finalBalance, err := builder.L2.Client.BalanceAt(ctx, filteredAddr, nil)
	require.NoError(t, err)
	require.Equal(t, initialBalance, finalBalance, "filtered address balance should not change")

	// Verify filtering-report service received the report
	report := reportAPI.NextReport(t)
	CheckCommonReportFields(t, ctx, builder, report, delayedTx)
	checkDelayedReportFields(t, report)
	// Position 1: internal ArbOS start-block tx is at 0, delayed user tx follows at 1
	require.Equal(t, uint64(1), report.PositionInBlock, "positionInBlock should be 1 (first user tx after internal start-block tx)")

	require.NotEmpty(t, report.FilteredAddresses)
	foundTo := false
	for _, addr := range report.FilteredAddresses {
		if addr.Address == filteredAddr && addr.Reason == filterTypes.ReasonTo {
			require.Nil(t, addr.EventRuleMatch,
				"direct address filter should not have EventRuleMatch")
			foundTo = true
			break
		}
	}
	require.True(t, foundTo,
		"report should contain filtered address with reason 'to'")
}

// TestDelayedMessageFilterResumeNotBlockedByLaterUnfinalizedMessage asserts that the filtered
// message processing resumes as soon as its onchain-filter condition is met, regardless of a later
// message's finality.
func TestDelayedMessageFilterResumeNotBlockedByLaterUnfinalizedMessage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const finalizeDistance = uint64(20)
	// Number of delayed messages this test enqueues: the filtered one and the later one.
	const numDelayedMessages = uint64(2)

	builder := setupFilteredTxTestBuilder(t, ctx)
	builder.nodeConfig.DelayedSequencer.FinalizeDistance = int64(finalizeDistance)
	builder.nodeConfig.DelayedSequencer.UseMergeFinality = false
	// Freeze the parent chain: with the batch poster posting to L1, the head would keep advancing and
	// eventually finalize the later message. The test drives L1 advancement explicitly instead.
	builder.nodeConfig.BatchPoster.Enable = false

	builder.L2Info.GenerateAccount("FilteredUser")
	builder.L2Info.GenerateAccount("Sender")
	builder.L2Info.GenerateAccount("Receiver")
	builder.L2Info.GenerateAccount("Filterer")

	s3Filter := setupFakeS3AddressFilter(t, builder)
	cleanup := builder.Build(t)
	defer cleanup()

	builder.L2.TransferBalance(t, "Owner", "Sender", big.NewInt(1e18), builder.L2Info)
	builder.L2.TransferBalance(t, "Owner", "Filterer", big.NewInt(1e18), builder.L2Info)

	// Grant Filterer the transaction filterer role so it can add tx hashes to the onchain filter.
	ownerTxOpts := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	require.NoError(t, err)
	grantTx, err := arbOwner.AddTransactionFilterer(&ownerTxOpts, builder.L2Info.GetAddress("Filterer"))
	require.NoError(t, err)
	_, err = builder.L2.EnsureTxSucceeded(grantTx)
	require.NoError(t, err)

	// Block transfers to FilteredUser.
	filteredAddr := builder.L2Info.GetAddress("FilteredUser")
	s3Filter.setFilteredAddresses(t, ctx, builder.L2.ExecNode, []common.Address{filteredAddr})

	delayedCountBefore := getDelayedCount(t, builder.L2.ConsensusNode)

	// The filtered delayed message (transfer to FilteredUser).
	filteredTx := builder.L2Info.PrepareTx("Sender", "FilteredUser", builder.L2Info.TransferGas, big.NewInt(1e12), nil)
	filteredTxHash, filteredDelayedMsgL1Block := sendDelayedTx(t, ctx, builder, filteredTx)

	// Open a small gap (smaller than finalizeDistance) of plain L1 blocks (these do not create delayed
	// messages), then send the later delayed message.
	AdvanceL1(t, ctx, builder.L1.Client, builder.L1Info, 2)
	laterTx := builder.L2Info.PrepareTx("Sender", "Receiver", builder.L2Info.TransferGas, big.NewInt(1e12), nil)
	_, laterDelayedMsgL1Block := sendDelayedTx(t, ctx, builder, laterTx)
	require.Greater(t, laterDelayedMsgL1Block, filteredDelayedMsgL1Block, "the later message must land in a later L1 block than the filtered one")
	require.Less(t, laterDelayedMsgL1Block-filteredDelayedMsgL1Block, finalizeDistance, "gap between the two messages must be smaller than the finalize distance")

	// Phase A: the L1 head currently sits at the later message's block, so nothing is finalized yet
	// (L1 head minus finalizeDistance stays below filteredDelayedMsgL1Block). Wait until BOTH delayed
	// messages are read into the DB. This removes the race where the delayed sequencer (which derives
	// finality from the L1 head) could finalize and halt on the filtered message before the inbox
	// reader has read the later one - the only pass that records waitingForFinalizedBlock is the
	// initial halt pass, so the later message must already be present by then.
	//
	// The expected delayed count increment is +2: only the two SendL2Message calls (the filtered and
	// later messages) add delayed messages; the gap-filling AdvanceL1 blocks are plain Faucet->Faucet
	// L1 transfers that never touch the delayed inbox, so they add nothing to the delayed count.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if getDelayedCount(t, builder.L2.ConsensusNode) == delayedCountBefore+numDelayedMessages {
			break
		}
		<-time.After(50 * time.Millisecond)
	}
	count := getDelayedCount(t, builder.L2.ConsensusNode)
	require.Equal(t, delayedCountBefore+numDelayedMessages, count, "both delayed messages must be read into the delayed DB before crossing the filtered message's finality")

	// Phase B: advance L1 so the finalized block (L1 head minus finalizeDistance) reaches
	// filteredDelayedMsgL1Block: the filtered message is finalized, the later message (at a higher
	// block) is not. That precondition is a range, not a point. Every head below
	// laterDelayedMsgL1Block + finalizeDistance holds it, leaving a margin of
	// (laterDelayedMsgL1Block - filteredDelayedMsgL1Block) blocks. The harness seals one block per
	// transaction the test sends, so the head stops at the bottom of that range. Because the later
	// message is already read, the halt pass deterministically records waitingForFinalizedBlock =
	// laterDelayedMsgL1Block.
	advanceL1To(t, ctx, builder, filteredDelayedMsgL1Block+finalizeDistance)
	l1Head, err := builder.L1.Client.BlockNumber(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, l1Head, filteredDelayedMsgL1Block+finalizeDistance, "the filtered message must be finalized")
	require.Less(t, l1Head, laterDelayedMsgL1Block+finalizeDistance, "the later message must not be finalized yet")

	// The sequencer halts on the filtered message and, on the same pass, records that it is waiting
	// for the later message's finality.
	waitForDelayedSequencerHaltOnHashes(t, ctx, builder, []common.Hash{filteredTxHash}, 10*time.Second)
	waitForDelayedSequencerFinalizedBlock(t, ctx, builder, laterDelayedMsgL1Block,
		"the sequencer to wait on the later message's finality while halted on the filtered one",
		5*time.Second)

	// Satisfy the filtered message's onchain-filter condition. This adds an L2 tx only - it does NOT
	// advance L1 (the batch poster is disabled), so the later message stays unfinalized and resume
	// passes are driven purely by the rescan timer.
	addTxHashToOnChainFilter(t, ctx, builder, filteredTxHash, "Filterer")

	// The filtered message is finalized and now bypassable, so it must resume without waiting for the
	// later, still-unfinalized message.
	var headAtResume uint64
	waitForFilteredTxState(t, ctx, builder,
		"the delayed sequencer to resume the finalized, onchain-filtered message without waiting for the "+
			"later unfinalized message to finalize; staying halted would mean the waitingForFinalizedBlock "+
			"gate incorrectly blocks the filtered-tx resume",
		15*time.Second,
		func(_ []common.Hash, waiting bool) bool {
			if waiting {
				return false
			}
			headAtResume, err = builder.L1.Client.BlockNumber(ctx)
			require.NoError(t, err)
			return true
		})
	require.Less(t, headAtResume, laterDelayedMsgL1Block+finalizeDistance, "the filtered message must resume while the later message is still unfinalized")

	// After resuming, the filtered message is sequenced as a bypassed (no-op) tx with a failed receipt status.
	receipt, err := WaitForTx(ctx, builder.L2.Client, filteredTxHash, 10*time.Second)
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusFailed, receipt.Status, "bypassed filtered tx should have failed receipt status")
	finalBalance, err := builder.L2.Client.BalanceAt(ctx, filteredAddr, nil)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(0).Uint64(), finalBalance.Uint64(), "filtered address should not receive funds")
}

// deployAddressFilterTestContractForDelayed deploys the AddressFilterTest contract via regular L2 tx.
func deployAddressFilterTestContractForDelayed(t *testing.T, ctx context.Context, builder *NodeBuilder) (common.Address, *localgen.AddressFilterTest) {
	t.Helper()
	auth := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	addr, tx, contract, err := localgen.DeployAddressFilterTest(&auth, builder.L2.Client)
	require.NoError(t, err, "could not deploy AddressFilterTest contract")
	_, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)
	return addr, contract
}

// prepareDelayedContractCall prepares a delayed tx that calls a contract method.
func prepareDelayedContractCall(t *testing.T, builder *NodeBuilder, sender string, contract common.Address, data []byte) *types.Transaction {
	t.Helper()
	info := builder.L2Info.GetInfoWithPrivKey(sender)
	nonce := info.Nonce.Add(1) - 1
	chainID := builder.L2Info.Signer.ChainID()

	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		GasTipCap: big.NewInt(1e9),
		GasFeeCap: big.NewInt(1e12),
		Gas:       500000,
		To:        &contract,
		Value:     big.NewInt(0),
		Data:      data,
	})

	signedTx, err := types.SignTx(tx, types.NewLondonSigner(chainID), info.PrivateKey)
	require.NoError(t, err)
	return signedTx
}

// retryableFilterTestParams holds common params for retryable filter tests.
type retryableFilterTestParams struct {
	builder            *NodeBuilder
	ctx                context.Context
	delayedInbox       *bridgegen.Inbox
	delayedBridge      *arbnode.DelayedBridge
	filtererName       string
	fundsRecipientAddr common.Address
	s3Filter           *fakeS3AddressFilter
}

// lookupRetryableSubmissionTx parses the L1 receipt's delayed message and returns
// the unique ArbitrumSubmitRetryableTx it produced.
func lookupRetryableSubmissionTx(t *testing.T, p *retryableFilterTestParams, l1Receipt *types.Receipt) *types.Transaction {
	t.Helper()
	messages, err := p.delayedBridge.LookupMessagesInRange(p.ctx, l1Receipt.BlockNumber, l1Receipt.BlockNumber, nil)
	require.NoError(t, err)
	require.NotEmpty(t, messages, "no delayed messages found")
	var submissionTxs []*types.Transaction
	for _, message := range messages {
		if message.Message.Header.Kind != arbostypes.L1MessageType_SubmitRetryable {
			continue
		}
		txs, _, err := arbos.ParseL2Transactions(message.Message, devTestChainConfig().ChainID, params.MaxDebugArbosVersionSupported)
		require.NoError(t, err)
		for _, tx := range txs {
			if tx.Type() == types.ArbitrumSubmitRetryableTxType {
				submissionTxs = append(submissionTxs, tx)
			}
		}
	}
	require.Len(t, submissionTxs, 1, "expected exactly 1 retryable submission tx")
	return submissionTxs[0]
}

// setupRetryableFilterTest sets up a node for retryable filtering tests.
// It creates a Filterer account with the transaction-filterer role.
// When setFundsRecipient is true, it also sets the filteredFundsRecipient.
func setupRetryableFilterTest(t *testing.T, ctx context.Context, setFundsRecipient bool, eventFilterRules []eventfilter.EventRule) (*retryableFilterTestParams, func()) {
	t.Helper()
	builder := setupFilteredTxTestBuilder(t, ctx)
	if eventFilterRules != nil {
		builder.WithEventFilterRules(eventFilterRules)
	}
	s3Filter := setupFakeS3AddressFilter(t, builder)
	cleanup := builder.Build(t)

	delayedInbox, err := bridgegen.NewInbox(builder.L1Info.GetAddress("Inbox"), builder.L1.Client)
	require.NoError(t, err)

	delayedBridge, err := arbnode.NewDelayedBridge(builder.L1.Client, builder.L1Info.GetAddress("Bridge"), 0)
	require.NoError(t, err)

	builder.L2Info.GenerateAccount("Filterer")
	builder.L2Info.GenerateAccount("FundsRecipient")
	builder.L2.TransferBalance(t, "Owner", "Filterer", big.NewInt(1e18), builder.L2Info)

	ownerTxOpts := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	require.NoError(t, err)

	tx, err := arbOwner.AddTransactionFilterer(&ownerTxOpts, builder.L2Info.GetAddress("Filterer"))
	require.NoError(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)

	fundsRecipientAddr := builder.L2Info.GetAddress("FundsRecipient")
	if setFundsRecipient {
		tx, err = arbOwner.SetFilteredFundsRecipient(&ownerTxOpts, fundsRecipientAddr)
		require.NoError(t, err)
		_, err = builder.L2.EnsureTxSucceeded(tx)
		require.NoError(t, err)
	}

	return &retryableFilterTestParams{
		builder:            builder,
		ctx:                ctx,
		delayedInbox:       delayedInbox,
		delayedBridge:      delayedBridge,
		filtererName:       "Filterer",
		fundsRecipientAddr: fundsRecipientAddr,
		s3Filter:           s3Filter,
	}, cleanup
}

// submitRetryableViaL1 submits a retryable ticket via the L1 delayed inbox.
// Returns the L1 receipt and the L2 submission tx hash (ticketId).
func submitRetryableViaL1(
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
	gasLimit := big.NewInt(100000)
	return submitRetryableViaL1WithGasLimit(t, p, l1Sender, destAddr, callValue, beneficiary, feeRefundAddr, data, gasLimit)
}

func submitRetryableViaL1WithGasLimit(
	t *testing.T,
	p *retryableFilterTestParams,
	l1Sender string,
	destAddr common.Address,
	callValue *big.Int,
	beneficiary common.Address,
	feeRefundAddr common.Address,
	data []byte,
	gasLimit *big.Int,
) (*types.Receipt, common.Hash) {
	t.Helper()

	deposit := arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12))
	maxSubmissionCost := big.NewInt(1e16)
	maxFeePerGas := big.NewInt(l2pricing.InitialBaseFeeWei * 2)

	l1opts := p.builder.L1Info.GetDefaultTransactOpts(l1Sender, p.ctx)
	l1opts.Value = deposit
	l1tx, err := p.delayedInbox.CreateRetryableTicket(
		&l1opts,
		destAddr,
		callValue,
		maxSubmissionCost,
		feeRefundAddr,
		beneficiary,
		gasLimit,
		maxFeePerGas,
		data,
	)
	require.NoError(t, err)

	l1Receipt, err := p.builder.L1.EnsureTxSucceeded(l1tx)
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusSuccessful, l1Receipt.Status)

	l2Tx := lookupRetryableSubmissionTx(t, p, l1Receipt)
	return l1Receipt, l2Tx.Hash()
}

// TestDelayedMessageFilterCatchesEventFilter verifies that the delayed
// message PostTxFilter runs the event filter. A normal delayed tx that
// emits a Transfer event naming a filtered address causes the sequencer
// to halt. After adding the tx hash to the onchain filter, the sequencer
// resumes and the tx is processed.
func TestDelayedMessageFilterCatchesEventFilter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	selector, _, err := eventfilter.CanonicalSelectorFromEvent("Transfer(address,address,uint256)")
	require.NoError(t, err)
	rules := []eventfilter.EventRule{{
		Event:          "Transfer(address,address,uint256)",
		Selector:       selector,
		TopicAddresses: []int{1, 2},
	}}

	arbOSInit := &params.ArbOSInit{
		TransactionFilteringEnabled: true,
	}
	builder := NewNodeBuilder(ctx).
		DefaultConfig(t, true).
		WithArbOSVersion(params.ArbosVersion_60).
		WithArbOSInit(arbOSInit).
		WithEventFilterRules(rules)
	builder.isSequencer = true
	builder.nodeConfig.DelayedSequencer.Enable = true
	builder.nodeConfig.DelayedSequencer.FinalizeDistance = 1

	filteringReportStack, reportAPI := SetupFilteringReport(t)
	builder.execConfig.TransactionFiltering.FilteringReportRPCClient.URL = filteringReportStack.HTTPEndpoint()
	s3Filter := setupFakeS3AddressFilter(t, builder)
	cleanup := builder.Build(t)
	defer cleanup()

	builder.L2Info.GenerateAccount("Sender")
	builder.L2Info.GenerateAccount("Filterer")
	builder.L2Info.GenerateAccount("FilteredTarget")
	builder.L2.TransferBalance(t, "Owner", "Sender", big.NewInt(1e18), builder.L2Info)
	builder.L2.TransferBalance(t, "Owner", "Filterer", big.NewInt(1e18), builder.L2Info)

	// Grant Filterer the transaction filterer role
	ownerTxOpts := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	require.NoError(t, err)
	tx, err := arbOwner.AddTransactionFilterer(&ownerTxOpts, builder.L2Info.GetAddress("Filterer"))
	require.NoError(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)

	senderAddr := builder.L2Info.GetAddress("Sender")
	filteredAddr := builder.L2Info.GetAddress("FilteredTarget")

	contractAddr, _ := deployAddressFilterTestContractForDelayed(t, ctx, builder)

	s3Filter.setFilteredAddresses(t, ctx, builder.L2.ExecNode, []common.Address{filteredAddr})

	contractABI, err := localgen.AddressFilterTestMetaData.GetAbi()
	require.NoError(t, err)
	callData, err := contractABI.Pack("emitTransfer", senderAddr, filteredAddr)
	require.NoError(t, err)

	delayedTx := prepareDelayedContractCall(t, builder, "Sender", contractAddr, callData)
	txHash, _ := sendDelayedTx(t, ctx, builder, delayedTx)

	advanceL1ForDelayed(t, ctx, builder)

	// Sequencer should halt because event filter detects the Transfer event
	// with the filtered address in a topic
	waitForDelayedSequencerHaltOnHashes(t, ctx, builder, []common.Hash{txHash}, 10*time.Second)

	// Verify filtering report
	report := reportAPI.NextReport(t)
	CheckCommonReportFields(t, ctx, builder, report, delayedTx)
	checkDelayedReportFields(t, report)
	// Position 1: internal ArbOS start-block tx is at 0, delayed user tx follows at 1
	require.Equal(t, uint64(1), report.PositionInBlock, "positionInBlock should be 1 (first user tx after internal start-block tx)")

	foundEventRule := false
	for _, addr := range report.FilteredAddresses {
		if addr.Address == filteredAddr && addr.Reason == filterTypes.ReasonEventRule {
			require.NotNil(t, addr.EventRuleMatch, "event rule match should be populated")
			require.Equal(t, "Transfer(address,address,uint256)", addr.EventRuleMatch.MatchedEvent)
			require.Equal(t, 2, addr.EventRuleMatch.MatchedTopicIndex,
				"filteredAddr is in topic index 2 (the 'to' parameter)")
			require.NotNil(t, addr.EventRuleMatch.RawLog, "raw log should be populated")

			rawLog := addr.EventRuleMatch.RawLog
			require.Equal(t, contractAddr, rawLog.Address,
				"raw log emitter should be the contract")
			require.Len(t, rawLog.Topics, 3, "Transfer has selector + 2 indexed params")
			require.Equal(t, crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)")), rawLog.Topics[0],
				"first topic should be Transfer event selector")
			require.Equal(t, common.BytesToHash(senderAddr.Bytes()), rawLog.Topics[1],
				"second topic should be sender (from)")
			require.Equal(t, common.BytesToHash(filteredAddr.Bytes()), rawLog.Topics[2],
				"third topic should be filtered target (to)")
			expectedData := common.BigToHash(big.NewInt(1))
			require.Equal(t, expectedData.Bytes(), []byte(rawLog.Data),
				"data should be ABI-encoded uint256(1)")

			foundEventRule = true
			break
		}
	}
	require.True(t, foundEventRule,
		"report should contain filtered address with event_rule reason")

	// Add tx hash to onchain filter to allow it through
	addTxHashToOnChainFilter(t, ctx, builder, txHash, "Filterer")

	waitForDelayedSequencerResume(t, ctx, builder, 10*time.Second)

	advanceL1ForDelayed(t, ctx, builder)

	// Tx should now be processed (as a filtered no-op with failed receipt)
	receipt, err := WaitForTx(ctx, builder.L2.Client, txHash, time.Second*10)
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusFailed, receipt.Status,
		"filtered tx should have failed receipt status")
}
