// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"math/big"

	"github.com/ethereum/go-ethereum/arbitrum/filter"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/retryables"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// cascadeGas is the gas limit of a retryable whose auto-redeem chains through
// several redeems before the one that touches the filtered address.
const cascadeGas = 1_000_000

func init() {
	for _, c := range []struct {
		name string
		cascade
	}{
		{"AutoRedeemFilteredDepth1", cascade{path: autoRedeem, depth: 1, report: true}},
		{"AutoRedeemCascadeDepth2", cascade{path: autoRedeem, depth: 2}},
		{"AutoRedeemCascadeDepth3", cascade{path: autoRedeem, depth: 3}},
		{"AutoRedeemCascadeDepth4", cascade{path: autoRedeem, depth: 4}},
		{"L2ManualRedeemCascadeDepth2", cascade{path: l2ManualRedeem, depth: 2}},
		{"L2ManualRedeemCascadeDepth3", cascade{path: l2ManualRedeem, depth: 3}},
		{"L1DelayedManualRedeemCascadeDepth2", cascade{path: l1DelayedManualRedeem, depth: 2}},
		{"L1DelayedManualRedeemCascadeDepth3", cascade{path: l1DelayedManualRedeem, depth: 3}},
		{"AutoRedeemCascadeDepth2_EventFilter", cascade{path: autoRedeem, depth: 2, eventFilter: true}},
		{"AutoRedeemCascadeDepth3_EventFilter", cascade{path: autoRedeem, depth: 3, eventFilter: true}},
	} {
		opts := []systest.TestOption{withFilteredDelayedSequencing}
		if c.eventFilter {
			opts = append(opts, withTransferRule)
		}
		if c.report {
			opts = append(opts, withFilteringReport)
		}
		systest.TestCase(testRunRetryableFiltering, c.name, c.cascade, opts...)
	}
	systest.TestCase(testRunRetryableFilteringFanoutAutoRedeem, "DirtyLast", false, withFilteredDelayedSequencing)
	systest.TestCase(testRunRetryableFilteringFanoutAutoRedeem, "DirtyFirst", true, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableFilteringAutoRedeemFilteredDepth1_Create2, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableFilteringAutoRedeemCascadeWithCallValue, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableFilteringL2ManualRedeemCascadeWithCallValue, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableFilteringStorageRollbackAtIntermediateChainLevel, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableFilteringCleanRetryableBeforeDeepDirtyChain, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableFilteringAutoRedeemCascadeDepth3_NumTriesReset, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableFilteringL2ContractChainToRedeemFiltered, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableFilteringFanoutL2ManualRedeemDirtyLast, withFilteredDelayedSequencing)
}

// redeemPath is how the root retryable A gets redeemed.
type redeemPath int

const (
	autoRedeem redeemPath = iota
	l2ManualRedeem
	l1DelayedManualRedeem
)

// cascade is a chain of retryables, each redeeming the next, whose last one
// touches a filtered address.
type cascade struct {
	path redeemPath
	// depth counts the retryables in the chain, A included.
	depth int
	// eventFilter makes the last retryable emit a Transfer naming the filtered
	// address instead of calling it.
	eventFilter bool
	// report is whether the case checks the filtering report of an auto-redeemed A.
	report bool
}

// testRunRetryableFiltering checks that redeeming A reverts the whole chain as a
// group, leaves every ticket in place, and that A redeems once the filter is cleared.
func testRunRetryableFiltering(c cascade) systest.Scenario {
	return func(env *systest.Env) {
		recipient := setupRetryableFiltering(env)
		beneficiary := cleanBeneficiary(env)
		if c.path != autoRedeem {
			env.L2.Info.GenerateAccount("Redeemer")
			env.L2.TransferBalance("Owner", "Redeemer", big.NewInt(1e18))
		}
		auth := env.L2.TransactOpts("Owner")
		to, _ := deployAddressFilterTest(env, &auth)
		var filtered common.Address
		var data []byte
		if c.eventFilter {
			env.L2.Info.GenerateAccount("FilteredTarget")
			filtered = env.L2.Info.GetAddress("FilteredTarget")
			data = packAddressFilterTest(env, "emitTransfer", beneficiary, filtered)
		} else {
			filtered, _ = deployAddressFilterTest(env, &auth)
			data = packAddressFilterTest(env, "callTarget", filtered)
		}

		// Every ticket below A waits for its redeem, the last one first. A manually
		// redeemed A waits too.
		var tickets []common.Hash
		waiting := c.depth - 1
		if c.path != autoRedeem {
			waiting = c.depth
		}
		for range waiting {
			ticket := submitRetryableWithoutAutoRedeem(env, to, common.Big0, beneficiary, data)
			tickets = append(tickets, ticket)
			to, data = types.ArbRetryableTxAddress, packRedeem(env, ticket)
		}
		env.L2.SetFilteredAddresses(filtered)

		switch c.path {
		case autoRedeem:
			gas := uint64(autoRedeemGas)
			if c.depth > 2 {
				gas = cascadeGas
			}
			ticketA := submitRetryable(env, "Faucet", to, common.Big0, beneficiary, beneficiary, data, gas)
			env.L1.WaitForDelayBlocks()
			if c.report {
				report := nextReport(env, filteringReport.Get(env).endpoint)
				checkDelayedReport(env, report, ticketA)
				requireDirectFilteredAddress(env, report, filtered, filter.ReasonCallTarget)
			}
			verifyCascadingRedeemFiltered(env, ticketA, recipient)
			tickets = append(tickets, ticketA)
		case l2ManualRedeem:
			opts := env.L2.TransactOpts("Redeemer")
			_, err := arbRetryableTx(env).Redeem(&opts, tickets[len(tickets)-1])
			env.ErrorContains(err, "cascading redeem filtered", "a manual redeem of the chain")
		case l1DelayedManualRedeem:
			ticketA := tickets[len(tickets)-1]
			redeemTx := env.L2.Info.PrepareTxTo("Redeemer", &types.ArbRetryableTxAddress, 500_000, common.Big0, packRedeem(env, ticketA))
			env.True(redeemTx.Hash() != ticketA, "the redeem tx's hash should differ from A's ticket id")
			env.PostSignedTxToDelayedInbox(redeemTx)
			env.L1.WaitForDelayBlocks()
			bypassHalt(env, redeemTx.Hash())
		}

		for _, ticket := range tickets {
			requireTicketExists(env, ticket)
		}
		redeemCleanly(env, "CleanRedeemer", tickets[len(tickets)-1], redeemGas)
		for _, ticket := range tickets {
			requireTicketDeleted(env, ticket)
		}
	}
}

// deploySimple deploys the Simple contract, whose redeemAllAndCreateAddresses
// redeems several tickets in one call.
func deploySimple(env *systest.Env) common.Address {
	auth := env.L2.TransactOpts("Owner")
	addr, tx, _, err := localgen.DeploySimple(&auth, env.L2.Client)
	env.L2.Succeeds(tx, err)
	return addr
}

func packFanout(env *systest.Env, tickets ...common.Hash) []byte {
	simpleABI, err := localgen.SimpleMetaData.GetAbi()
	env.Require(err)
	ids := make([][32]byte, len(tickets))
	for i, ticket := range tickets {
		ids[i] = ticket
	}
	data, err := simpleABI.Pack("redeemAllAndCreateAddresses", ids, []common.Address{})
	env.Require(err)
	return data
}

// testRunRetryableFilteringFanoutAutoRedeem checks an auto-redeem that redeems a clean
// and a dirty ticket in turn. Whichever comes first, the group revert unwinds both.
func testRunRetryableFilteringFanoutAutoRedeem(dirtyFirst bool) systest.Scenario {
	return func(env *systest.Env) {
		recipient := setupRetryableFiltering(env)
		beneficiary := cleanBeneficiary(env)
		simple := deploySimple(env)
		auth := env.L2.TransactOpts("Owner")
		caller, _ := deployAddressFilterTest(env, &auth)
		filtered, _ := deployAddressFilterTest(env, &auth)
		clean := submitRetryableWithoutAutoRedeem(env, caller, common.Big0, beneficiary, packAddressFilterTest(env, "noop"))
		dirty := submitRetryableWithoutAutoRedeem(env, caller, common.Big0, beneficiary, packAddressFilterTest(env, "callTarget", filtered))
		env.L2.SetFilteredAddresses(filtered)

		order := []common.Hash{clean, dirty}
		if dirtyFirst {
			order = []common.Hash{dirty, clean}
		}
		ticketA := submitRetryable(env, "Faucet", simple, common.Big0, beneficiary, beneficiary, packFanout(env, order...), redeemGas)
		env.L1.WaitForDelayBlocks()
		verifyCascadingRedeemFiltered(env, ticketA, recipient)

		requireTicketExists(env, clean)
		requireTicketExists(env, dirty)
		redeemCleanly(env, "CleanRedeemer", ticketA, redeemGas)
		for _, ticket := range []common.Hash{ticketA, clean, dirty} {
			requireTicketDeleted(env, ticket)
		}
	}
}

func testRunRetryableFilteringAutoRedeemFilteredDepth1_Create2(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	beneficiary := cleanBeneficiary(env)
	auth := env.L2.TransactOpts("Owner")
	caller, callerContract := deployAddressFilterTest(env, &auth)
	salt := [32]byte{42}
	created, err := callerContract.ComputeCreate2Address(env.L2.CallOpts(), salt)
	env.Require(err)
	env.L2.SetFilteredAddresses(created)

	ticketA := submitRetryable(env, "Faucet", caller, common.Big0, beneficiary, beneficiary,
		packAddressFilterTest(env, "create2Contract", salt), autoRedeemGas)
	env.L1.WaitForDelayBlocks()
	verifyCascadingRedeemFiltered(env, ticketA, recipient)
	env.Empty(env.L2.CodeAt(created, nil), "the reverted redeem should deploy no contract")

	redeemCleanly(env, "CleanRedeemer", ticketA, 0)
	env.NotEmpty(env.L2.CodeAt(created, nil), "the clean redeem should deploy the contract")
}

// testRunRetryableFilteringAutoRedeemCascadeWithCallValue checks that the group revert
// keeps B's call value in its escrow.
func testRunRetryableFilteringAutoRedeemCascadeWithCallValue(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	beneficiary := cleanBeneficiary(env)
	auth := env.L2.TransactOpts("Owner")
	caller, _ := deployAddressFilterTest(env, &auth)
	filtered, _ := deployAddressFilterTest(env, &auth)
	callValue := big.NewInt(1e7)
	ticketB := submitRetryableWithoutAutoRedeem(env, caller, callValue, beneficiary, packAddressFilterTest(env, "callTarget", filtered))
	escrowB := retryables.RetryableEscrowAddress(ticketB)
	env.L2.SetFilteredAddresses(filtered)

	ticketA := submitRetryable(env, "Faucet", types.ArbRetryableTxAddress, common.Big0, beneficiary, beneficiary, packRedeem(env, ticketB), cascadeGas)
	env.L1.WaitForDelayBlocks()
	verifyCascadingRedeemFiltered(env, ticketA, recipient)

	env.EqualBig(callValue, env.L2.BalanceAt(escrowB), "B's escrow should keep the call value")
	requireTicketExists(env, ticketB)
	redeemCleanly(env, "CleanRedeemer", ticketA, redeemGas)
	env.Zero(env.L2.BalanceAt(escrowB).Sign(), "the clean redeem should drain B's escrow")
}

func testRunRetryableFilteringL2ManualRedeemCascadeWithCallValue(env *systest.Env) {
	setupRetryableFiltering(env)
	beneficiary := cleanBeneficiary(env)
	env.L2.Info.GenerateAccount("Redeemer")
	env.L2.TransferBalance("Owner", "Redeemer", big.NewInt(1e18))
	auth := env.L2.TransactOpts("Owner")
	caller, _ := deployAddressFilterTest(env, &auth)
	filtered, _ := deployAddressFilterTest(env, &auth)
	callValue := big.NewInt(1e6)
	ticketB := submitRetryableWithoutAutoRedeem(env, caller, callValue, beneficiary, packAddressFilterTest(env, "callTarget", filtered))
	ticketA := submitRetryableWithoutAutoRedeem(env, types.ArbRetryableTxAddress, common.Big0, beneficiary, packRedeem(env, ticketB))
	escrowB := retryables.RetryableEscrowAddress(ticketB)
	env.EqualBig(callValue, env.L2.BalanceAt(escrowB), "B's escrow before the redeem")

	env.L2.SetFilteredAddresses(filtered)
	opts := env.L2.TransactOpts("Redeemer")
	_, err := arbRetryableTx(env).Redeem(&opts, ticketA)
	env.ErrorContains(err, "cascading redeem filtered", "a manual redeem of the chain")

	env.EqualBig(callValue, env.L2.BalanceAt(escrowB), "B's escrow should keep the call value")
	requireTicketExists(env, ticketB)
	redeemCleanly(env, "CleanRedeemer", ticketA, redeemGas)
	env.Zero(env.L2.BalanceAt(escrowB).Sign(), "the clean redeem should drain B's escrow")
}

// testRunRetryableFilteringStorageRollbackAtIntermediateChainLevel checks that the group
// revert rolls back B's storage write: B bumps a counter, then redeems C, whose call
// touches the filtered address.
func testRunRetryableFilteringStorageRollbackAtIntermediateChainLevel(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	beneficiary := cleanBeneficiary(env)
	auth := env.L2.TransactOpts("Owner")
	caller, callerContract := deployAddressFilterTest(env, &auth)
	innerCaller, _ := deployAddressFilterTest(env, &auth)
	filtered, _ := deployAddressFilterTest(env, &auth)
	dummyBefore, err := callerContract.Dummy(env.L2.CallOpts())
	env.Require(err)

	ticketC := submitRetryableWithoutAutoRedeem(env, innerCaller, common.Big0, beneficiary, packAddressFilterTest(env, "callTarget", filtered))
	ticketB := submitRetryableWithoutAutoRedeem(env, caller, common.Big0, beneficiary, packAddressFilterTest(env, "incrementDummyThenRedeem", ticketC))
	env.L2.SetFilteredAddresses(filtered)
	ticketA := submitRetryable(env, "Faucet", types.ArbRetryableTxAddress, common.Big0, beneficiary, beneficiary, packRedeem(env, ticketB), cascadeGas)
	env.L1.WaitForDelayBlocks()
	verifyCascadingRedeemFiltered(env, ticketA, recipient)

	dummyAfter, err := callerContract.Dummy(env.L2.CallOpts())
	env.Require(err)
	env.EqualBig(dummyBefore, dummyAfter, "the group revert should roll back B's counter bump")
	requireTicketExists(env, ticketB)
	requireTicketExists(env, ticketC)
}

// testRunRetryableFilteringCleanRetryableBeforeDeepDirtyChain checks that a dirty
// depth-3 chain's revert leaves an earlier, already committed clean retryable alone.
func testRunRetryableFilteringCleanRetryableBeforeDeepDirtyChain(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	beneficiary := cleanBeneficiary(env)
	auth := env.L2.TransactOpts("Owner")
	caller, _ := deployAddressFilterTest(env, &auth)
	cleanTarget, _ := deployAddressFilterTest(env, &auth)
	filtered, _ := deployAddressFilterTest(env, &auth)
	ticketC := submitRetryableWithoutAutoRedeem(env, caller, common.Big0, beneficiary, packAddressFilterTest(env, "callTarget", filtered))
	ticketB := submitRetryableWithoutAutoRedeem(env, types.ArbRetryableTxAddress, common.Big0, beneficiary, packRedeem(env, ticketC))

	cleanTicket := submitRetryable(env, "Faucet", caller, common.Big0, beneficiary, beneficiary,
		packAddressFilterTest(env, "callTarget", cleanTarget), autoRedeemGas)
	env.L1.WaitForDelayBlocks()
	env.Equal(types.ReceiptStatusSuccessful, env.L2.WaitForReceipt(cleanTicket).Status, "the clean submission should succeed")
	requireTicketDeleted(env, cleanTicket)

	env.L2.SetFilteredAddresses(filtered)
	ticketA := submitRetryable(env, "Faucet", types.ArbRetryableTxAddress, common.Big0, beneficiary, beneficiary, packRedeem(env, ticketB), cascadeGas)
	env.L1.WaitForDelayBlocks()
	verifyCascadingRedeemFiltered(env, ticketA, recipient)

	requireTicketExists(env, ticketB)
	requireTicketExists(env, ticketC)
	requireTicketDeleted(env, cleanTicket)
}

// submitRetryableWithFailingAutoRedeem submits a retryable whose gas limit schedules
// its auto-redeem but leaves the inner call about 100 gas, and waits for that
// auto-redeem to fail. The ticket then has one try.
func submitRetryableWithFailingAutoRedeem(env *systest.Env, to, beneficiary common.Address, data []byte) common.Hash {
	gas := params.TxGas + 100
	for _, b := range data {
		if b == 0 {
			gas += params.TxDataZeroGas
		} else {
			gas += params.TxDataNonZeroGasEIP2028
		}
	}
	ticketId := submitRetryable(env, "Faucet", to, common.Big0, beneficiary, beneficiary, data, gas)
	env.L1.WaitForDelayBlocks()
	receipt := env.L2.WaitForReceipt(ticketId)
	env.Equal(types.ReceiptStatusSuccessful, receipt.Status, "the submission should succeed")
	var retryTxHash common.Hash
	for _, log := range receipt.Logs {
		if event, err := arbRetryableTx(env).ParseRedeemScheduled(*log); err == nil {
			retryTxHash = common.Hash(event.RetryTxHash)
		}
	}
	env.True(retryTxHash != common.Hash{}, "the submission should schedule an auto-redeem")
	env.Equal(types.ReceiptStatusFailed, env.L2.WaitForReceipt(retryTxHash).Status, "the starved auto-redeem should fail")
	return ticketId
}

// testRunRetryableFilteringAutoRedeemCascadeDepth3_NumTriesReset checks that the group
// revert restores the try counts of tickets that already had a failed try.
func testRunRetryableFilteringAutoRedeemCascadeDepth3_NumTriesReset(env *systest.Env) {
	recipient := setupRetryableFiltering(env)
	beneficiary := cleanBeneficiary(env)
	auth := env.L2.TransactOpts("Owner")
	caller, _ := deployAddressFilterTest(env, &auth)
	filtered, _ := deployAddressFilterTest(env, &auth)
	ticketC := submitRetryableWithFailingAutoRedeem(env, caller, beneficiary, packAddressFilterTest(env, "callTarget", filtered))
	ticketB := submitRetryableWithFailingAutoRedeem(env, types.ArbRetryableTxAddress, beneficiary, packRedeem(env, ticketC))
	env.L2.SetFilteredAddresses(filtered)

	ticketA := submitRetryable(env, "Faucet", types.ArbRetryableTxAddress, common.Big0, beneficiary, beneficiary, packRedeem(env, ticketB), cascadeGas)
	env.L1.WaitForDelayBlocks()
	verifyCascadingRedeemFiltered(env, ticketA, recipient)

	requireTicketExists(env, ticketB)
	requireTicketExists(env, ticketC)
	env.Equal(uint64(1), redeemCleanly(env, "CleanRedeemer", ticketC, 0), "C's try count should be back to its one failed try")
	requireTicketDeleted(env, ticketC)
}

// testRunRetryableFilteringL2ContractChainToRedeemFiltered checks a redeem reached
// through two contract calls: EOA -> contractA.forwardCall -> contractB.forwardCall ->
// ArbRetryableTx.redeem.
func testRunRetryableFilteringL2ContractChainToRedeemFiltered(env *systest.Env) {
	setupRetryableFiltering(env)
	beneficiary := cleanBeneficiary(env)
	env.L2.Info.GenerateAccount("Redeemer")
	env.L2.TransferBalance("Owner", "Redeemer", big.NewInt(1e18))
	auth := env.L2.TransactOpts("Owner")
	_, contractA := deployAddressFilterTest(env, &auth)
	contractB, _ := deployAddressFilterTest(env, &auth)
	filtered, _ := deployAddressFilterTest(env, &auth)
	caller, _ := deployAddressFilterTest(env, &auth)
	ticketId := submitRetryableWithoutAutoRedeem(env, caller, common.Big0, beneficiary, packAddressFilterTest(env, "callTarget", filtered))
	env.L2.SetFilteredAddresses(filtered)

	forwardToRedeem := packAddressFilterTest(env, "forwardCall", types.ArbRetryableTxAddress, packRedeem(env, ticketId))
	opts := env.L2.TransactOpts("Redeemer")
	_, err := contractA.ForwardCall(&opts, contractB, forwardToRedeem)
	env.ErrorContains(err, "cascading redeem filtered", "a redeem behind two contract calls")

	requireTicketExists(env, ticketId)
	redeemCleanly(env, "CleanRedeemer", ticketId, redeemGas)
	requireTicketDeleted(env, ticketId)
}

// testRunRetryableFilteringFanoutL2ManualRedeemDirtyLast checks a manual redeem of A,
// which redeems a clean and then a dirty ticket.
func testRunRetryableFilteringFanoutL2ManualRedeemDirtyLast(env *systest.Env) {
	setupRetryableFiltering(env)
	beneficiary := cleanBeneficiary(env)
	env.L2.Info.GenerateAccount("Redeemer")
	env.L2.TransferBalance("Owner", "Redeemer", big.NewInt(1e18))
	simple := deploySimple(env)
	auth := env.L2.TransactOpts("Owner")
	caller, _ := deployAddressFilterTest(env, &auth)
	filtered, _ := deployAddressFilterTest(env, &auth)
	clean := submitRetryableWithoutAutoRedeem(env, caller, common.Big0, beneficiary, packAddressFilterTest(env, "noop"))
	dirty := submitRetryableWithoutAutoRedeem(env, caller, common.Big0, beneficiary, packAddressFilterTest(env, "callTarget", filtered))
	ticketA := submitRetryableWithoutAutoRedeem(env, simple, common.Big0, beneficiary, packFanout(env, clean, dirty))
	env.L2.SetFilteredAddresses(filtered)

	opts := env.L2.TransactOpts("Redeemer")
	opts.GasLimit = redeemGas
	_, err := arbRetryableTx(env).Redeem(&opts, ticketA)
	env.ErrorContains(err, "cascading redeem filtered", "a manual redeem of the fanout")

	for _, ticket := range []common.Hash{ticketA, clean, dirty} {
		requireTicketExists(env, ticket)
	}
	redeemCleanly(env, "CleanRedeemer", ticketA, redeemGas)
	for _, ticket := range []common.Hash{ticketA, clean, dirty} {
		requireTicketDeleted(env, ticket)
	}
}
