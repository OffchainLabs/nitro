// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
)

// autoRedeemGas is a retryable's gas limit when the scenario wants its auto-redeem.
const autoRedeemGas = 100_000

// redeemGas is a manual redeem's fixed gas limit. Gas estimation of nested
// redeems, as in a fanout, processes the scheduled txs twice: they share one log
// context, so ScheduledTxes() rereads the RedeemScheduled events already handled.
const redeemGas = 10_000_000

// setupRetryableFiltering adds Filterer and makes FundsRecipient the chain's
// filtered funds recipient. FundsRecipient starts unfunded, so any balance it
// ends with came from a redirect.
func setupRetryableFiltering(env *systest.Env) common.Address {
	addFilterer(env)
	env.L2.Info.GenerateAccount("FundsRecipient")
	recipient := env.L2.Info.GetAddress("FundsRecipient")
	owner := systest.Bind(env.L2, precompilesgen.NewArbOwner, types.ArbOwnerAddress)
	opts := env.L2.TransactOpts("Owner")
	env.L2.Succeeds(owner.SetFilteredFundsRecipient(&opts, recipient))
	return recipient
}

// submitRetryable creates a retryable ticket through the L1 inbox from l1Sender,
// with a deposit that covers it, and returns the ticket id. A zero gasLimit
// schedules no auto-redeem.
func submitRetryable(env *systest.Env, l1Sender string, to common.Address, callValue *big.Int,
	beneficiary, feeRefund common.Address, data []byte, gasLimit uint64) common.Hash {
	opts := env.L1.TransactOpts(l1Sender)
	opts.Value = arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12))
	l1Receipt := env.L1.Succeeds(env.L1.DelayedInbox().CreateRetryableTicket(&opts, to, callValue,
		big.NewInt(1e16), feeRefund, beneficiary, arbmath.UintToBig(gasLimit), big.NewInt(l2pricing.InitialBaseFeeWei*2), data))
	return env.LookupL2Tx(l1Receipt).Hash()
}

// submitUnsafeRetryable creates a retryable ticket through unsafeCreateRetryableTicket,
// which skips the L1 funding checks, so the scenario can underfund it.
func submitUnsafeRetryable(env *systest.Env, l1Sender string, to common.Address, deposit, callValue, maxSubmissionCost *big.Int,
	beneficiary, feeRefund common.Address) common.Hash {
	opts := env.L1.TransactOpts(l1Sender)
	opts.Value = deposit
	l1Receipt := env.L1.Succeeds(env.L1.DelayedInbox().UnsafeCreateRetryableTicket(&opts, to, callValue,
		maxSubmissionCost, feeRefund, beneficiary, big.NewInt(autoRedeemGas), big.NewInt(l2pricing.InitialBaseFeeWei*2), nil))
	return env.LookupL2Tx(l1Receipt).Hash()
}

// submitRetryableWithoutAutoRedeem submits a clean retryable with a zero gas limit and
// waits for its ticket, which survives for a manual redeem.
func submitRetryableWithoutAutoRedeem(env *systest.Env, to common.Address, callValue *big.Int, beneficiary common.Address, data []byte) common.Hash {
	ticketId := submitRetryable(env, "Faucet", to, callValue, beneficiary, beneficiary, data, 0)
	env.L1.WaitForDelayBlocks()
	env.Equal(types.ReceiptStatusSuccessful, env.L2.WaitForReceipt(ticketId).Status, "the clean submission should succeed")
	requireTicketExists(env, ticketId)
	return ticketId
}

// redeemCleanly clears the filter and redeems ticketId from a new account, then
// returns the redeem's sequence number, which counts the ticket's earlier tries.
// A zero gasLimit estimates it, and estimation fails if the retry fails.
func redeemCleanly(env *systest.Env, redeemer string, ticketId common.Hash, gasLimit uint64) uint64 {
	env.L2.SetFilteredAddresses()
	env.L2.Info.GenerateAccount(redeemer)
	env.L2.TransferBalance("Owner", redeemer, big.NewInt(1e18))
	opts := env.L2.TransactOpts(redeemer)
	opts.GasLimit = gasLimit
	return redeemScheduledSeqNum(env, env.L2.Succeeds(arbRetryableTx(env).Redeem(&opts, ticketId)))
}

// bypassHalt waits for the delayed sequencer to halt on exactly hash, adds hash
// to the onchain filter and returns its receipt, which fails as a filtered tx's does.
func bypassHalt(env *systest.Env, hash common.Hash) *types.Receipt {
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{hash})
	env.L2.AddFilteredTransaction("Filterer", hash)
	env.L2.WaitForDelayedSequencerResume()
	receipt := env.L2.WaitForReceipt(hash)
	env.Equal(types.ReceiptStatusFailed, receipt.Status, "filtered tx %v should fail", hash)
	return receipt
}

func requireNotHalted(env *systest.Env, why string) {
	_, waiting := env.L2.Internals().Exec.WaitingForFilteredTx(nil)
	env.False(waiting, "the delayed sequencer should not be halted: %s", why)
}

// verifyCascadingRedeemFiltered checks the checkpoint-and-revert path of a
// retryable whose auto-redeem touched a filtered address. Once ticketId is in
// the onchain filter, the submission reruns as filtered: it fails, keeps its
// ticket with beneficiary as the redirected beneficiary, and schedules no redeem.
func verifyCascadingRedeemFiltered(env *systest.Env, ticketId common.Hash, beneficiary common.Address) *types.Receipt {
	receipt := bypassHalt(env, ticketId)
	requireTicketExists(env, ticketId)
	got, err := arbRetryableTx(env).GetBeneficiary(env.L2.CallOpts(), ticketId)
	env.Require(err)
	env.Equal(beneficiary, got, "the beneficiary should be redirected")

	block, err := env.L2.Client.BlockByNumber(env.Ctx, receipt.BlockNumber)
	env.Require(err)
	for _, tx := range block.Transactions() {
		env.True(tx.Type() != types.ArbitrumRetryTxType, "the filtered submission's block should hold no redeem")
	}
	blockNumber := rpc.BlockNumber(receipt.BlockNumber.Int64())
	receipts, err := env.L2.Client.BlockReceipts(env.Ctx, rpc.BlockNumberOrHash{BlockNumber: &blockNumber})
	env.Require(err)
	var gasUsed uint64
	for _, r := range receipts {
		env.True(r.Type != types.ArbitrumRetryTxType, "the filtered submission's block should hold no redeem receipt")
		gasUsed += r.GasUsed
	}
	env.Equal(block.GasUsed(), gasUsed, "the block's gas should match its receipts'")
	return receipt
}

func arbRetryableTx(env *systest.Env) *precompilesgen.ArbRetryableTx {
	return systest.Bind(env.L2, precompilesgen.NewArbRetryableTx, types.ArbRetryableTxAddress)
}

func requireTicketExists(env *systest.Env, ticketId common.Hash) {
	_, err := arbRetryableTx(env).GetTimeout(env.L2.CallOpts(), ticketId)
	env.Require(err, "ticket %v should exist", ticketId)
}

func requireTicketDeleted(env *systest.Env, ticketId common.Hash) {
	_, err := arbRetryableTx(env).GetTimeout(env.L2.CallOpts(), ticketId)
	env.Error(err, "ticket %v should not exist", ticketId)
}

// redeemScheduledSeqNum is the sequence number in receipt's RedeemScheduled event,
// which counts the ticket's earlier tries.
func redeemScheduledSeqNum(env *systest.Env, receipt *types.Receipt) uint64 {
	events := arbRetryableTx(env)
	for _, log := range receipt.Logs {
		if event, err := events.ParseRedeemScheduled(*log); err == nil {
			return event.SequenceNum
		}
	}
	env.Fail("the redeem should emit RedeemScheduled")
	return 0
}

// packRedeem is calldata for ArbRetryableTx.redeem(ticketId).
func packRedeem(env *systest.Env, ticketId common.Hash) []byte {
	retryableABI, err := precompilesgen.ArbRetryableTxMetaData.GetAbi()
	env.Require(err)
	data, err := retryableABI.Pack("redeem", ticketId)
	env.Require(err)
	return data
}

// packAddressFilterTest is calldata for method on an AddressFilterTest contract.
func packAddressFilterTest(env *systest.Env, method string, args ...any) []byte {
	contractABI, err := localgen.AddressFilterTestMetaData.GetAbi()
	env.Require(err)
	data, err := contractABI.Pack(method, args...)
	env.Require(err)
	return data
}
