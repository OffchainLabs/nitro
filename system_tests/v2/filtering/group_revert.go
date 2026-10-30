// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/execution/gethexec/eventfilter"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func init() {
	systest.Test(testRunRetryableAutoRedeemCallsFilteredAddress, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableAutoRedeemCreatesAtFilteredAddress, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableAutoRedeemSelfDestructsToFilteredAddress, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableAutoRedeemStaticCallsFilteredAddress, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableAutoRedeemEmitsTransferToFilteredAddress, withFilteredDelayedSequencing, withTransferRule)
	systest.Test(testRunManualRedeemGroupRevert, withFilteredDelayedSequencing)
	systest.Test(testRunDelayedManualRedeemGroupRevert, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableGroupRevertDoesNotAffectCleanRetryable, withFilteredDelayedSequencing)
	systest.Test(testRunSequentialRetryableGroupReverts, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableGroupRevertSkipFinaliseSafety, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableGroupRevertWithChainedRedeems, withFilteredDelayedSequencing)
}

// withTransferRule filters the ERC-20 Transfer event by the addresses in its topics.
var withTransferRule = systest.WithExecConfigOverride(func(c *gethexec.Config) {
	c.TransactionFiltering.EventFilter.Rules = []eventfilter.EventRule{transferEventRule("Transfer(address,address,uint256)", 1, 2)}
})

// cleanBeneficiary creates CleanBeneficiary, for a retryable whose own addresses
// are clean.
func cleanBeneficiary(env *systest.Env) common.Address {
	env.L2.Info.GenerateAccount("CleanBeneficiary")
	return env.L2.Info.GetAddress("CleanBeneficiary")
}

// requireAutoRedeemGroupReverted submits a retryable with clean outer fields whose
// auto-redeem calls to with data and touches a filtered address. The submission
// and the redeem revert as a group, and the submission reruns as filtered.
func requireAutoRedeemGroupReverted(env *systest.Env, recipient, beneficiary, to common.Address, callValue *big.Int, data []byte) {
	ticketId := submitRetryable(env, "Faucet", to, callValue, beneficiary, beneficiary, data, autoRedeemGas)
	env.L1.WaitForDelayBlocks()
	verifyCascadingRedeemFiltered(env, ticketId, recipient)
}

func testRunRetryableAutoRedeemCallsFilteredAddress(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	auth := env.L2.TransactOpts("Owner")
	caller, _ := deployAddressFilterTest(env, &auth)
	target, _ := deployAddressFilterTest(env, &auth)
	env.L2.SetFilteredAddresses(target)

	requireAutoRedeemGroupReverted(env, recipient, cleanBeneficiary(env), caller, common.Big0, packAddressFilterTest(env, "callTarget", target))
}

func testRunRetryableAutoRedeemCreatesAtFilteredAddress(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	auth := env.L2.TransactOpts("Owner")
	caller, _ := deployAddressFilterTest(env, &auth)
	nonce, err := env.L2.Client.NonceAt(env.Ctx, caller, nil)
	env.Require(err)
	created := crypto.CreateAddress(caller, nonce)
	env.L2.SetFilteredAddresses(created)

	requireAutoRedeemGroupReverted(env, recipient, cleanBeneficiary(env), caller, common.Big0, packAddressFilterTest(env, "createContract"))
	env.Empty(env.L2.CodeAt(created, nil), "the reverted redeem should deploy no contract")
}

func testRunRetryableAutoRedeemSelfDestructsToFilteredAddress(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	auth := env.L2.TransactOpts("Owner")
	contract, _ := deployAddressFilterTest(env, &auth)
	env.L2.Info.GenerateAccount("FilteredBeneficiary")
	filtered := env.L2.Info.GetAddress("FilteredBeneficiary")
	env.L2.SetFilteredAddresses(filtered)
	filteredBefore := env.L2.BalanceAt(filtered)

	requireAutoRedeemGroupReverted(env, recipient, cleanBeneficiary(env), contract, big.NewInt(1e16), packAddressFilterTest(env, "selfDestructTo", filtered))
	env.EqualBig(filteredBefore, env.L2.BalanceAt(filtered), "the reverted SELFDESTRUCT should pay the filtered beneficiary nothing")
}

func testRunRetryableAutoRedeemStaticCallsFilteredAddress(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	auth := env.L2.TransactOpts("Owner")
	caller, _ := deployAddressFilterTest(env, &auth)
	target, _ := deployAddressFilterTest(env, &auth)
	env.L2.SetFilteredAddresses(target)

	requireAutoRedeemGroupReverted(env, recipient, cleanBeneficiary(env), caller, common.Big0, packAddressFilterTest(env, "staticcallTargetInTx", target))
}

// testRunRetryableAutoRedeemEmitsTransferToFilteredAddress checks a redeem caught by
// the event filter: it emits a Transfer naming a filtered address.
func testRunRetryableAutoRedeemEmitsTransferToFilteredAddress(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	auth := env.L2.TransactOpts("Owner")
	contract, _ := deployAddressFilterTest(env, &auth)
	env.L2.Info.GenerateAccount("FilteredTarget")
	filtered := env.L2.Info.GetAddress("FilteredTarget")
	env.L2.SetFilteredAddresses(filtered)
	beneficiary := cleanBeneficiary(env)

	requireAutoRedeemGroupReverted(env, recipient, beneficiary, contract, common.Big0, packAddressFilterTest(env, "emitTransfer", beneficiary, filtered))
}

// submitRetryableWithoutAutoRedeem submits a clean retryable with a zero gas limit and
// waits for its ticket, which survives for a manual redeem.
func submitRetryableWithoutAutoRedeem(env *systest.Env, to, beneficiary common.Address, data []byte) common.Hash {
	ticketId := submitRetryable(env, "Faucet", to, common.Big0, beneficiary, beneficiary, data, 0)
	env.L1.WaitForDelayBlocks()
	env.Equal(types.ReceiptStatusSuccessful, env.L2.WaitForReceipt(ticketId).Status, "the clean submission should succeed")
	requireTicketExists(env, ticketId)
	return ticketId
}

// redeemCleanly clears the filter and redeems ticketId from a new account, then
// returns the redeem's sequence number, which counts the ticket's earlier tries.
func redeemCleanly(env *systest.Env, redeemer string, ticketId common.Hash) uint64 {
	env.L2.SetFilteredAddresses()
	env.L2.Info.GenerateAccount(redeemer)
	env.L2.TransferBalance("Owner", redeemer, big.NewInt(1e18))
	opts := env.L2.TransactOpts(redeemer)
	return redeemScheduledSeqNum(env, env.L2.Succeeds(arbRetryableTx(env).Redeem(&opts, ticketId)))
}

// testRunManualRedeemGroupRevert checks that an L2 redeem whose execution touches a
// filtered address is dropped as a group, and its try is rolled back.
func testRunManualRedeemGroupRevert(env *systest.Env) {
	setupRetryableFiltering(env)
	env.L2.Info.GenerateAccount("Redeemer")
	env.L2.TransferBalance("Owner", "Redeemer", big.NewInt(1e18))
	auth := env.L2.TransactOpts("Owner")
	caller, _ := deployAddressFilterTest(env, &auth)
	target, _ := deployAddressFilterTest(env, &auth)
	ticketId := submitRetryableWithoutAutoRedeem(env, caller, cleanBeneficiary(env), packAddressFilterTest(env, "callTarget", target))
	targetBefore := env.L2.BalanceAt(target)

	env.L2.SetFilteredAddresses(target)
	opts := env.L2.TransactOpts("Redeemer")
	_, err := arbRetryableTx(env).Redeem(&opts, ticketId)
	env.ErrorContains(err, "cascading redeem filtered", "a redeem that touches a filtered address")

	requireTicketExists(env, ticketId)
	env.EqualBig(targetBefore, env.L2.BalanceAt(target), "the group revert should leave the target untouched")
	env.Zero(redeemCleanly(env, "CleanRedeemer", ticketId), "the dropped redeem's try should be rolled back")
}

// testRunDelayedManualRedeemGroupRevert checks a redeem sent as a delayed signed tx.
// The sequencer halts on that tx's hash, not on the ticket id.
func testRunDelayedManualRedeemGroupRevert(env *systest.Env) {
	setupRetryableFiltering(env)
	env.L2.Info.GenerateAccount("ManualRedeemer")
	env.L2.TransferBalance("Owner", "ManualRedeemer", big.NewInt(1e18))
	auth := env.L2.TransactOpts("Owner")
	caller, _ := deployAddressFilterTest(env, &auth)
	target, _ := deployAddressFilterTest(env, &auth)
	beneficiary := cleanBeneficiary(env)
	ticketId := submitRetryableWithoutAutoRedeem(env, caller, beneficiary, packAddressFilterTest(env, "callTarget", target))
	targetBefore := env.L2.BalanceAt(target)

	env.L2.SetFilteredAddresses(target)
	retryableABI, err := precompilesgen.ArbRetryableTxMetaData.GetAbi()
	env.Require(err)
	redeemData, err := retryableABI.Pack("redeem", ticketId)
	env.Require(err)
	redeemTx := env.L2.Info.PrepareTxTo("ManualRedeemer", &types.ArbRetryableTxAddress, 500_000, common.Big0, redeemData)
	env.True(redeemTx.Hash() != ticketId, "the redeem tx's hash should differ from the ticket id")
	env.PostSignedTxToDelayedInbox(redeemTx)
	env.L1.WaitForDelayBlocks()
	bypassHalt(env, redeemTx.Hash())

	requireTicketExists(env, ticketId)
	requireBeneficiary(env, ticketId, beneficiary, "the submission was in an earlier block, so its beneficiary stays")
	env.EqualBig(targetBefore, env.L2.BalanceAt(target), "the filtered target should be untouched")
	env.Zero(redeemCleanly(env, "CleanRedeemer", ticketId), "the filtered redeem's try should be rolled back")
}

// testRunRetryableGroupRevertDoesNotAffectCleanRetryable checks that a dirty
// retryable's group revert leaves an earlier, already committed clean one alone.
func testRunRetryableGroupRevertDoesNotAffectCleanRetryable(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	beneficiary := cleanBeneficiary(env)
	auth := env.L2.TransactOpts("Owner")
	caller, _ := deployAddressFilterTest(env, &auth)
	cleanTarget, _ := deployAddressFilterTest(env, &auth)
	dirtyTarget, _ := deployAddressFilterTest(env, &auth)
	env.L2.SetFilteredAddresses(dirtyTarget)

	cleanTicket := submitRetryable(env, "Faucet", caller, common.Big0, beneficiary, beneficiary,
		packAddressFilterTest(env, "callTarget", cleanTarget), autoRedeemGas)
	dirtyTicket := submitRetryable(env, "Faucet", caller, common.Big0, beneficiary, beneficiary,
		packAddressFilterTest(env, "callTarget", dirtyTarget), autoRedeemGas)
	env.L1.WaitForDelayBlocks()

	env.Equal(types.ReceiptStatusSuccessful, env.L2.WaitForReceipt(cleanTicket).Status, "the clean submission should succeed")
	requireTicketDeleted(env, cleanTicket)
	verifyCascadingRedeemFiltered(env, dirtyTicket, recipient)
}

// testRunSequentialRetryableGroupReverts checks that two dirty retryables each
// halt the delayed sequencer in turn.
func testRunSequentialRetryableGroupReverts(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	beneficiary := cleanBeneficiary(env)
	auth := env.L2.TransactOpts("Owner")
	caller, _ := deployAddressFilterTest(env, &auth)
	target1, _ := deployAddressFilterTest(env, &auth)
	target2, _ := deployAddressFilterTest(env, &auth)
	env.L2.SetFilteredAddresses(target1, target2)

	ticket1 := submitRetryable(env, "Faucet", caller, common.Big0, beneficiary, beneficiary,
		packAddressFilterTest(env, "callTarget", target1), autoRedeemGas)
	ticket2 := submitRetryable(env, "Faucet", caller, common.Big0, beneficiary, beneficiary,
		packAddressFilterTest(env, "callTarget", target2), autoRedeemGas)
	env.L1.WaitForDelayBlocks()

	env.L2.WaitForDelayedSequencerHalt([]common.Hash{ticket1})
	env.L2.AddFilteredTransaction("Filterer", ticket1)
	// The sequencer resumes for ticket1 and halts on ticket2 at once, so the
	// scenario waits for the second halt, not for a resume between them.
	bypassHalt(env, ticket2)
	env.Equal(types.ReceiptStatusFailed, env.L2.WaitForReceipt(ticket1).Status, "ticket1's submission")

	requireBeneficiary(env, ticket1, recipient, "ticket1's beneficiary should be redirected")
	requireBeneficiary(env, ticket2, recipient, "ticket2's beneficiary should be redirected")
}

// testRunRetryableGroupRevertSkipFinaliseSafety checks that the group revert rolls back
// the tentative redeem's storage writes: staticcallTargetInTx bumps a counter before
// its STATICCALL to the filtered target.
func testRunRetryableGroupRevertSkipFinaliseSafety(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	auth := env.L2.TransactOpts("Owner")
	caller, callerContract := deployAddressFilterTest(env, &auth)
	target, _ := deployAddressFilterTest(env, &auth)
	env.L2.SetFilteredAddresses(target)
	dummyBefore, err := callerContract.Dummy(env.L2.CallOpts())
	env.Require(err)
	targetBefore := env.L2.BalanceAt(target)

	requireAutoRedeemGroupReverted(env, recipient, cleanBeneficiary(env), caller, common.Big0, packAddressFilterTest(env, "staticcallTargetInTx", target))

	dummyAfter, err := callerContract.Dummy(env.L2.CallOpts())
	env.Require(err)
	env.EqualBig(dummyBefore, dummyAfter, "the group revert should roll back the tentative redeem's storage write")
	env.EqualBig(targetBefore, env.L2.BalanceAt(target), "the filtered target should be untouched")
}

// testRunRetryableGroupRevertWithChainedRedeems checks a group of A's submission, A's
// redeem and the redeem of B that A's redeem schedules. B's redeem touches a filtered
// address, so the whole group reverts, and B's ticket and try count survive.
func testRunRetryableGroupRevertWithChainedRedeems(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	beneficiary := cleanBeneficiary(env)
	auth := env.L2.TransactOpts("Owner")
	innerTarget, _ := deployAddressFilterTest(env, &auth)
	filtered, _ := deployAddressFilterTest(env, &auth)
	env.L2.SetFilteredAddresses(filtered)

	ticketB := submitRetryableWithoutAutoRedeem(env, innerTarget, beneficiary, packAddressFilterTest(env, "callTarget", filtered))
	retryableABI, err := precompilesgen.ArbRetryableTxMetaData.GetAbi()
	env.Require(err)
	redeemB, err := retryableABI.Pack("redeem", ticketB)
	env.Require(err)
	ticketA := submitRetryable(env, "Faucet", types.ArbRetryableTxAddress, common.Big0, beneficiary, beneficiary, redeemB, autoRedeemGas)
	env.L1.WaitForDelayBlocks()
	verifyCascadingRedeemFiltered(env, ticketA, recipient)

	requireTicketExists(env, ticketB)
	env.Zero(redeemCleanly(env, "Redeemer", ticketB), "the chained redeem's try on B should be rolled back")
}
