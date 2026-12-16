// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbos/retryables"
	arbosutil "github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
)

// retryableSender is an L1 account the scenarios filtering a retryable's L1 sender use.
const retryableSender = "RetryableSender"

func init() {
	systest.Test(testRunFilteredRetryableRedirectWithExplicitRecipient, withFilteredDelayedSequencing)
	systest.Test(testRunFilteredRetryableRedirectFallbackToNetworkFee, withFilteredDelayedSequencing)
	systest.Test(testRunFilteredRetryableNoRedirectWhenNotFiltered, withFilteredDelayedSequencing)
	systest.Test(testRunFilteredRetryableWithCallValue, withFilteredDelayedSequencing)
	systest.Test(testRunFilteredRetryableSequencerDoesNotReHalt, withFilteredDelayedSequencing)
	systest.Test(testRunUnderfundedRetryableFilteredBeneficiaryDoesNotHalt, withFilteredDelayedSequencing)
	systest.Test(testRunOnchainFilteredUnderfundedRetryableResolves, withFilteredDelayedSequencing)
	systest.Test(testRunEscrowFailureRefundToFilteredFeeRefundAddrHalts, withFilteredDelayedSequencing)
	systest.Test(testRunWellFundedRetryableFilteredBeneficiaryOnlyHalts, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableSubmissionFilteredL1SenderHalts, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableWithAutoRedeemFilteredL1SenderHaltsOnce, withFilteredDelayedSequencing)
}

// filteredUserAndDestination creates FilteredUser, filters it, and creates Destination.
func filteredUserAndDestination(env *systest.Env) (filtered, destination common.Address) {
	env.L2.Info.GenerateAccount("FilteredUser")
	env.L2.Info.GenerateAccount("Destination")
	filtered = env.L2.Info.GetAddress("FilteredUser")
	env.L2.SetFilteredAddresses(filtered)
	return filtered, env.L2.Info.GetAddress("Destination")
}

func requireBeneficiary(env *systest.Env, ticketId common.Hash, want common.Address, msg string) {
	got, err := arbRetryableTx(env).GetBeneficiary(env.L2.CallOpts(), ticketId)
	env.Require(err)
	env.Equal(want, got, msg)
}

// testRunFilteredRetryableRedirectWithExplicitRecipient checks that a filtered
// retryable's beneficiary and refunds go to the configured filtered funds recipient.
func testRunFilteredRetryableRedirectWithExplicitRecipient(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	filtered, destination := filteredUserAndDestination(env)
	filteredBefore := env.L2.BalanceAt(filtered)

	ticketId := submitRetryable(env, "Faucet", destination, common.Big0, filtered, filtered, nil, autoRedeemGas)
	env.L1.WaitForDelayBlocks()
	// Creating the retryable moves funds to the beneficiary and refund address.
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{ticketId})
	env.EqualBig(filteredBefore, env.L2.BalanceAt(filtered), "the filtered user's balance while halted")

	bypassHalt(env, ticketId)
	requireBeneficiary(env, ticketId, recipient, "the beneficiary should be redirected to FundsRecipient")
	env.EqualBig(filteredBefore, env.L2.BalanceAt(filtered), "the filtered user should receive nothing")
	env.True(env.L2.BalanceAt(recipient).Sign() > 0, "FundsRecipient should receive the fee refunds")
	requireNotHalted(env, "the filtered retryable is processed")
}

// testRunFilteredRetryableRedirectFallbackToNetworkFee checks that without a filtered
// funds recipient, the network fee account takes the redirected funds.
func testRunFilteredRetryableRedirectFallbackToNetworkFee(env *systest.Env) {
	addFilterer(env)
	ownerPublic := systest.Bind(env.L2, precompilesgen.NewArbOwnerPublic, types.ArbOwnerPublicAddress)
	networkFeeAccount, err := ownerPublic.GetNetworkFeeAccount(env.L2.CallOpts())
	env.Require(err)
	configured, err := ownerPublic.GetFilteredFundsRecipient(env.L2.CallOpts())
	env.Require(err)
	env.Equal(common.Address{}, configured, "no filtered funds recipient should be set")
	filtered, destination := filteredUserAndDestination(env)
	filteredBefore := env.L2.BalanceAt(filtered)
	networkFeeBefore := env.L2.BalanceAt(networkFeeAccount)

	ticketId := submitRetryable(env, "Faucet", destination, common.Big0, filtered, filtered, nil, autoRedeemGas)
	env.L1.WaitForDelayBlocks()
	bypassHalt(env, ticketId)

	requireBeneficiary(env, ticketId, networkFeeAccount, "the beneficiary should fall back to the network fee account")
	env.EqualBig(filteredBefore, env.L2.BalanceAt(filtered), "the filtered user should receive nothing")
	env.True(env.L2.BalanceAt(networkFeeAccount).Cmp(networkFeeBefore) > 0, "the network fee account should receive the fee refunds")
}

func testRunFilteredRetryableNoRedirectWhenNotFiltered(env *systest.Env) {
	setupRetryableFiltering(env)
	_, destination := filteredUserAndDestination(env)
	env.L2.Info.GenerateAccount("NormalBeneficiary")
	beneficiary := env.L2.Info.GetAddress("NormalBeneficiary")

	ticketId := submitRetryable(env, "Faucet", destination, common.Big0, beneficiary, beneficiary, nil, autoRedeemGas)
	env.L1.WaitForDelayBlocks()

	// The auto-redeem deletes the ticket, so its success is the evidence that nothing was filtered.
	env.Equal(types.ReceiptStatusSuccessful, env.L2.WaitForReceipt(ticketId).Status, "a clean retryable should succeed")
	requireNotHalted(env, "the retryable touches no filtered address")
}

func testRunFilteredRetryableWithCallValue(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	filtered, destination := filteredUserAndDestination(env)
	callValue := big.NewInt(1e6)

	ticketId := submitRetryable(env, "Faucet", destination, callValue, filtered, filtered, nil, autoRedeemGas)
	env.L1.WaitForDelayBlocks()
	bypassHalt(env, ticketId)

	requireBeneficiary(env, ticketId, recipient, "the beneficiary should be redirected")
	env.EqualBig(callValue, env.L2.BalanceAt(retryables.RetryableEscrowAddress(ticketId)), "the escrow should hold the call value")
	env.Zero(env.L2.BalanceAt(filtered).Sign(), "the filtered user should receive nothing")
	env.True(env.L2.BalanceAt(recipient).Sign() > 0, "FundsRecipient should receive the fee refunds")
}

// testRunFilteredRetryableSequencerDoesNotReHalt checks that a delayed message
// behind a filtered retryable goes through once the retryable is resolved.
func testRunFilteredRetryableSequencerDoesNotReHalt(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	filtered, destination := filteredUserAndDestination(env)
	env.L2.Info.GenerateAccount("NormalRecipient")
	env.L2.Info.GenerateAccount("Sender")
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
	normal := env.L2.Info.GetAddress("NormalRecipient")
	normalBefore := env.L2.BalanceAt(normal)

	ticketId := submitRetryable(env, "Faucet", destination, common.Big0, filtered, filtered, nil, autoRedeemGas)
	amount := big.NewInt(1e12)
	delayedTx := env.L2.Info.PrepareTx("Sender", "NormalRecipient", env.L2.Info.TransferGas, amount, nil)
	env.PostSignedTxToDelayedInbox(delayedTx)
	env.L1.WaitForDelayBlocks()
	bypassHalt(env, ticketId)
	// The resumed sequencer may reach the transfer in a later iteration.
	env.Equal(types.ReceiptStatusSuccessful, env.L2.WaitForReceipt(delayedTx.Hash()).Status, "the transfer behind it")

	requireBeneficiary(env, ticketId, recipient, "the beneficiary should be redirected")
	env.EqualBig(new(big.Int).Add(normalBefore, amount), env.L2.BalanceAt(normal), "the normal recipient")
	env.True(env.L2.BalanceAt(recipient).Sign() > 0, "FundsRecipient should receive the fee refunds")
	requireNotHalted(env, "the filtered retryable is processed")
}

// testRunUnderfundedRetryableFilteredBeneficiaryDoesNotHalt checks that a submission
// whose deposit can't pay its max submission fee fails before any funds move, so
// its filtered beneficiary doesn't halt the delayed sequencer.
func testRunUnderfundedRetryableFilteredBeneficiaryDoesNotHalt(env *systest.Env) {
	setupRetryableFiltering(env)
	filtered, destination := filteredUserAndDestination(env)

	ticketId := submitUnsafeRetryable(env, "Faucet", destination, big.NewInt(1), common.Big0, big.NewInt(1e16), filtered, filtered)
	env.L1.WaitForDelayBlocks()

	// The receipt only lands if the sequencer went past the filtered addresses.
	env.Equal(types.ReceiptStatusFailed, env.L2.WaitForReceipt(ticketId).Status, "an underfunded submission should fail")
	requireNotHalted(env, "an underfunded retryable moves no funds")
	requireTicketDeleted(env, ticketId)
	env.Zero(env.L2.BalanceAt(filtered).Sign(), "the filtered user should receive nothing")
}

// testRunOnchainFilteredUnderfundedRetryableResolves checks that a retryable in the
// onchain filter resolves even when its submission fails early, instead of
// halting the delayed sequencer on its hash again.
func testRunOnchainFilteredUnderfundedRetryableResolves(env *systest.Env) {
	setupRetryableFiltering(env)
	env.L1.Info.GenerateAccount(retryableSender)
	env.L1.TransferBalance("Faucet", retryableSender, big.NewInt(1e18))
	sender := env.L1.Info.GetAddress(retryableSender)
	env.L2.Info.GenerateAccount("Destination")
	destination := env.L2.Info.GetAddress("Destination")

	// The submission always touches its sender, so the underfunded submission still
	// halts even though none of the retryable's own addresses is filtered.
	env.L2.SetFilteredAddresses(sender, arbosutil.RemapL1Address(sender))
	ticketId := submitUnsafeRetryable(env, retryableSender, destination, big.NewInt(1), common.Big0, big.NewInt(1e16), destination, destination)
	env.L1.WaitForDelayBlocks()

	bypassHalt(env, ticketId)
	requireNotHalted(env, "the hash is in the onchain filter")
}

// testRunEscrowFailureRefundToFilteredFeeRefundAddrHalts checks a retryable whose
// creation aborts at the call-value escrow, after part of the submission fee was
// refunded to its filtered fee refund address.
func testRunEscrowFailureRefundToFilteredFeeRefundAddrHalts(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	filtered, destination := filteredUserAndDestination(env)
	env.Zero(env.L2.BalanceAt(recipient).Sign(), "FundsRecipient should start empty")

	// The deposit covers the max submission cost and exceeds the call value, so the
	// refund to the fee refund address is nonzero. It's below the call value plus
	// the actual submission fee, so the escrow transfer fails for any fee above 1 wei.
	callValue := big.NewInt(1e16)
	deposit := new(big.Int).Add(callValue, big.NewInt(1))
	ticketId := submitUnsafeRetryable(env, "Faucet", destination, deposit, callValue, big.NewInt(1e16), destination, filtered)
	env.L1.WaitForDelayBlocks()

	bypassHalt(env, ticketId)
	env.Zero(env.L2.BalanceAt(filtered).Sign(), "the filtered refund address should receive nothing")
	env.True(env.L2.BalanceAt(recipient).Sign() > 0, "FundsRecipient should receive the refund")
	requireNotHalted(env, "the filtered retryable is processed")
}

// testRunWellFundedRetryableFilteredBeneficiaryOnlyHalts checks that a filtered
// beneficiary alone halts the delayed sequencer, because a cancel can pay it the
// escrowed call value.
func testRunWellFundedRetryableFilteredBeneficiaryOnlyHalts(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	filtered, destination := filteredUserAndDestination(env)
	env.L2.Info.GenerateAccount("CleanRefund")

	ticketId := submitRetryable(env, "Faucet", destination, common.Big0, filtered, env.L2.Info.GetAddress("CleanRefund"), nil, autoRedeemGas)
	env.L1.WaitForDelayBlocks()
	bypassHalt(env, ticketId)

	requireBeneficiary(env, ticketId, recipient, "the beneficiary should be redirected to FundsRecipient")
	env.Zero(env.L2.BalanceAt(filtered).Sign(), "the filtered beneficiary should receive nothing")
	requireNotHalted(env, "the filtered retryable is processed")
}

// filterRetryableSender funds retryableSender on L1 and filters its original
// address only. The inbox always aliases a retryable's sender, so the filter can
// catch it only by de-aliasing.
func filterRetryableSender(env *systest.Env) common.Address {
	setupRetryableFiltering(env)
	env.L1.Info.GenerateAccount(retryableSender)
	// submitRetryable deposits 1e24 wei.
	env.L1.TransferBalance("Faucet", retryableSender, arbmath.BigMul(big.NewInt(2e12), big.NewInt(1e12)))
	env.L2.Info.GenerateAccount("Destination")
	env.L2.SetFilteredAddresses(env.L1.Info.GetAddress(retryableSender))
	return env.L2.Info.GetAddress("Destination")
}

// testRunRetryableSubmissionFilteredL1SenderHalts checks that the submission's own
// de-aliased sender halts the delayed sequencer. A zero gas limit skips the
// auto-redeem, whose retry tx would catch the sender too.
func testRunRetryableSubmissionFilteredL1SenderHalts(env *systest.Env) {
	destination := filterRetryableSender(env)
	ticketId := submitRetryable(env, retryableSender, destination, common.Big0, destination, destination, nil, 0)
	env.L1.WaitForDelayBlocks()
	bypassHalt(env, ticketId)
	requireNotHalted(env, "the filtered retryable is processed")
}

// testRunRetryableWithAutoRedeemFilteredL1SenderHaltsOnce checks that the submission
// and its auto-redeem, both flagging the filtered sender, halt on the ticket once.
// The halt wait requires exactly [ticketId], so a duplicated entry fails it.
func testRunRetryableWithAutoRedeemFilteredL1SenderHaltsOnce(env *systest.Env) {
	destination := filterRetryableSender(env)
	ticketId := submitRetryable(env, retryableSender, destination, common.Big0, destination, destination, nil, autoRedeemGas)
	env.L1.WaitForDelayBlocks()
	bypassHalt(env, ticketId)
	requireNotHalted(env, "the filtered retryable is processed")
}
