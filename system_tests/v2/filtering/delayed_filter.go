// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/arbitrum/filter"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	arbosutil "github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

var withShortFullRetry = systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
	c.Exec.TransactionFiltering.FilteredTxFullRetryInterval = 200 * time.Millisecond
})

func init() {
	systest.Test(testRunDelayedMessageFilterHaltDoesNotBlockRegularTxs, withFilteredDelayedSequencing)
	systest.Test(testRunDelayedMessageFilterBypass, withFilteredDelayedSequencing, withTransactionFilterer)
	systest.Test(testRunDisableDelayedSequencingFilterConfig, withFilteredDelayedSequencing,
		systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
			c.Exec.TransactionFiltering.DisableDelayedSequencingFilter = true
		}))
	systest.Test(testRunDelayedMessageFilterBlocksSubsequent, withFilteredDelayedSequencing, withTransactionFilterer)
	systest.Test(testRunDelayedMessageFilterBatch, withFilteredDelayedSequencing, withTransactionFilterer)
	systest.Test(testRunDelayedMessageFilterNonFilteredPasses, withFilteredDelayedSequencing)
	systest.TestCase(testRunDelayedMessageFilter, "Call", delayedCallTarget, withFilteredDelayedSequencing, withTransactionFilterer)
	systest.TestCase(testRunDelayedMessageFilter, "StaticCall", delayedStaticcallTarget, withFilteredDelayedSequencing, withTransactionFilterer)
	systest.TestCase(testRunDelayedMessageFilter, "Create", delayedCreate, withFilteredDelayedSequencing, withTransactionFilterer)
	systest.TestCase(testRunDelayedMessageFilter, "Create2", delayedCreate2, withFilteredDelayedSequencing, withTransactionFilterer)
	systest.TestCase(testRunDelayedMessageFilter, "Selfdestruct", delayedSelfdestruct, withFilteredDelayedSequencing, withTransactionFilterer)
	systest.Test(testRunDelayedMessageFilterTxHashesUpdateOnchainFilter, withFilteredDelayedSequencing, withShortFullRetry)
	systest.Test(testRunDelayedMessageFilterTxHashesUpdateAddressSetChange, withFilteredDelayedSequencing, withShortFullRetry)
	systest.Test(testRunFilteredArbitrumDepositTx, withFilteredDelayedSequencing)
	systest.Test(testRunDelayedMessageFilterAliasedSender, withFilteredDelayedSequencing)
	systest.Test(testRunDelayedMessageFilterHalting, withFilteredDelayedSequencing, withFilteringReport)
	systest.Test(testRunDelayedMessageFilterCatchesEventFilter, withFilteredDelayedSequencing, withFilteringReport, withTransferRule)
}

// postDelayedBatch posts txes as one delayed message and leaves it queued.
func postDelayedBatch(env *systest.Env, txes ...*types.Transaction) {
	data, err := gethexec.L2MessageBatchDataFromTxes(txes)
	env.Require(err)
	opts := env.L1.TransactOpts("User")
	env.L1.Succeeds(env.L1.DelayedInbox().SendL2Message(&opts, data))
}

func testRunDelayedMessageFilterHaltDoesNotBlockRegularTxs(env *systest.Env) {
	env.L2.Info.GenerateAccount("FilteredUser")
	env.L2.Info.GenerateAccount("Sender")
	env.L2.Info.GenerateAccount("RegularUser")
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
	filtered := env.L2.Info.GetAddress("FilteredUser")
	regular := env.L2.Info.GetAddress("RegularUser")
	filteredBefore := env.L2.BalanceAt(filtered)
	regularBefore := env.L2.BalanceAt(regular)

	env.L2.SetFilteredAddresses(filtered)
	delayedTx := env.L2.Info.PrepareTx("Sender", "FilteredUser", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	env.PostSignedTxToDelayedInbox(delayedTx)
	env.L1.WaitForDelayBlocks()
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{delayedTx.Hash()})

	env.L2.TransferBalance("Owner", "RegularUser", big.NewInt(1e12))
	env.EqualBig(new(big.Int).Add(regularBefore, big.NewInt(1e12)), env.L2.BalanceAt(regular),
		"a regular tx should be sequenced while delayed sequencing is halted")
	env.EqualBig(filteredBefore, env.L2.BalanceAt(filtered), "the filtered user's balance should not change while halted")
	_, waiting := env.L2.Internals().Exec.WaitingForFilteredTx(nil)
	env.True(waiting, "the delayed sequencer should still be halted after the regular tx")
}

func testRunDelayedMessageFilterHalting(env *systest.Env) {
	endpoint := filteringReport.Get(env).endpoint
	env.L2.Info.GenerateAccount("FilteredUser")
	env.L2.Info.GenerateAccount("Sender")
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
	filtered := env.L2.Info.GetAddress("FilteredUser")
	filteredBefore := env.L2.BalanceAt(filtered)

	env.L2.SetFilteredAddresses(filtered)
	delayedTx := env.L2.Info.PrepareTx("Sender", "FilteredUser", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	env.PostSignedTxToDelayedInbox(delayedTx)
	env.L1.WaitForDelayBlocks()
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{delayedTx.Hash()})
	env.EqualBig(filteredBefore, env.L2.BalanceAt(filtered), "the filtered user's balance should not change while halted")

	report := nextReport(env, endpoint)
	checkDelayedReport(env, report, delayedTx.Hash())
	requireDirectFilteredAddress(env, report, filtered, filter.ReasonTo)
}

// testRunDelayedMessageFilterCatchesEventFilter checks that a delayed tx emitting a
// `Transfer` to a filtered address halts the delayed sequencer until the tx is bypassed.
func testRunDelayedMessageFilterCatchesEventFilter(env *systest.Env) {
	endpoint := filteringReport.Get(env).endpoint
	addFilterer(env)
	env.L2.Info.GenerateAccount("Sender")
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
	sender := env.L2.Info.GetAddress("Sender")
	auth := env.L2.TransactOpts("Owner")
	emitter, _ := deployAddressFilterTest(env, &auth)
	filtered := testhelpers.RandomAddress()

	env.L2.SetFilteredAddresses(filtered)
	delayedTx := env.L2.Info.PrepareTxTo("Sender", &emitter, 500_000, common.Big0, packAddressFilterTest(env, "emitTransfer", sender, filtered))
	env.PostSignedTxToDelayedInbox(delayedTx)
	env.L1.WaitForDelayBlocks()
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{delayedTx.Hash()})

	report := nextReport(env, endpoint)
	checkDelayedReport(env, report, delayedTx.Hash())
	requireTransferRuleMatch(env, report, emitter, sender, filtered)

	bypassHalt(env, delayedTx.Hash())
}

// testRunDelayedMessageFilterBypass checks that a halted delayed tx runs as a
// no-op once the filterer service adds its hash to the onchain filter.
func testRunDelayedMessageFilterBypass(env *systest.Env) {
	sub := startTransactionFilterer(env)
	env.L2.Info.GenerateAccount("FilteredUser")
	env.L2.Info.GenerateAccount("Sender")
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
	filtered := env.L2.Info.GetAddress("FilteredUser")
	sender := env.L2.Info.GetAddress("Sender")
	filteredBefore := env.L2.BalanceAt(filtered)

	env.L2.SetFilteredAddresses(filtered)
	delayedTx := env.L2.Info.PrepareTx("Sender", "FilteredUser", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	env.PostSignedTxToDelayedInbox(delayedTx)
	env.L1.WaitForDelayBlocks()
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{delayedTx.Hash()})
	env.EqualBig(filteredBefore, env.L2.BalanceAt(filtered), "the filtered user's balance should not change while halted")

	senderNonceBefore, err := env.L2.Client.NonceAt(env.Ctx, sender, nil)
	env.Require(err)
	senderBalanceBefore := env.L2.BalanceAt(sender)

	env.Require(sub.SetSequencerClient(nil, env.L2.Client))
	env.L2.WaitForDelayedSequencerResume()

	receipt := env.L2.WaitForReceipt(delayedTx.Hash())
	env.Equal(types.ReceiptStatusFailed, receipt.Status, "a bypassed tx should fail")
	env.EqualBig(filteredBefore, env.L2.BalanceAt(filtered), "a bypassed tx should not move funds")
	senderNonceAfter, err := env.L2.Client.NonceAt(env.Ctx, sender, nil)
	env.Require(err)
	env.Equal(senderNonceBefore+1, senderNonceAfter, "a bypassed tx should still use the sender's nonce")
	env.True(env.L2.BalanceAt(sender).Cmp(senderBalanceBefore) < 0, "a bypassed tx should still charge gas")
}

func testRunDisableDelayedSequencingFilterConfig(env *systest.Env) {
	env.L2.Info.GenerateAccount("FilteredUser")
	env.L2.Info.GenerateAccount("Sender")
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
	filtered := env.L2.Info.GetAddress("FilteredUser")
	sender := env.L2.Info.GetAddress("Sender")
	filteredBefore := env.L2.BalanceAt(filtered)
	senderNonceBefore, err := env.L2.Client.NonceAt(env.Ctx, sender, nil)
	env.Require(err)
	senderBalanceBefore := env.L2.BalanceAt(sender)

	env.L2.SetFilteredAddresses(filtered)
	amount := big.NewInt(1e12)
	env.SendSignedTxViaL1(env.L2.Info.PrepareTx("Sender", "FilteredUser", env.L2.Info.TransferGas, amount, nil))

	env.EqualBig(new(big.Int).Add(filteredBefore, amount), env.L2.BalanceAt(filtered),
		"with the delayed sequencing filter off, the filtered user should receive funds")
	senderNonceAfter, err := env.L2.Client.NonceAt(env.Ctx, sender, nil)
	env.Require(err)
	env.Equal(senderNonceBefore+1, senderNonceAfter, "sender nonce")
	env.True(env.L2.BalanceAt(sender).Cmp(senderBalanceBefore) < 0, "the sender should pay for gas")
}

// testRunDelayedMessageFilterBlocksSubsequent checks that delayed messages behind a
// halted one wait for it.
func testRunDelayedMessageFilterBlocksSubsequent(env *systest.Env) {
	sub := startTransactionFilterer(env)
	for _, name := range []string{"FilteredUser", "NormalUser1", "NormalUser2", "Sender"} {
		env.L2.Info.GenerateAccount(name)
	}
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
	filtered := env.L2.Info.GetAddress("FilteredUser")
	normal1 := env.L2.Info.GetAddress("NormalUser1")
	normal2 := env.L2.Info.GetAddress("NormalUser2")
	sender := env.L2.Info.GetAddress("Sender")
	filteredBefore := env.L2.BalanceAt(filtered)
	normal1Before := env.L2.BalanceAt(normal1)
	normal2Before := env.L2.BalanceAt(normal2)
	senderBefore := env.L2.BalanceAt(sender)

	env.L2.SetFilteredAddresses(filtered)
	tx1 := env.L2.Info.PrepareTx("Sender", "FilteredUser", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	tx2 := env.L2.Info.PrepareTx("Sender", "NormalUser1", env.L2.Info.TransferGas, big.NewInt(2e12), nil)
	tx3 := env.L2.Info.PrepareTx("Sender", "NormalUser2", env.L2.Info.TransferGas, big.NewInt(3e12), nil)
	for _, tx := range []*types.Transaction{tx1, tx2, tx3} {
		env.PostSignedTxToDelayedInbox(tx)
	}
	env.L1.WaitForDelayBlocks()
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{tx1.Hash()})

	env.EqualBig(filteredBefore, env.L2.BalanceAt(filtered), "filtered user while halted")
	env.EqualBig(normal1Before, env.L2.BalanceAt(normal1), "normal user 1 while halted")
	env.EqualBig(normal2Before, env.L2.BalanceAt(normal2), "normal user 2 while halted")

	env.Require(sub.SetSequencerClient(nil, env.L2.Client))
	env.L2.WaitForDelayedSequencerResume()
	env.Equal(types.ReceiptStatusFailed, env.L2.WaitForReceipt(tx1.Hash()).Status, "the filtered tx should fail")
	env.Equal(types.ReceiptStatusSuccessful, env.L2.WaitForReceipt(tx2.Hash()).Status, "the second tx should succeed")
	env.Equal(types.ReceiptStatusSuccessful, env.L2.WaitForReceipt(tx3.Hash()).Status, "the third tx should succeed")

	env.EqualBig(filteredBefore, env.L2.BalanceAt(filtered), "the filtered tx should not move funds")
	env.EqualBig(new(big.Int).Add(normal1Before, big.NewInt(2e12)), env.L2.BalanceAt(normal1), "normal user 1 after resume")
	env.EqualBig(new(big.Int).Add(normal2Before, big.NewInt(3e12)), env.L2.BalanceAt(normal2), "normal user 2 after resume")
	env.True(env.L2.BalanceAt(sender).Cmp(new(big.Int).Sub(senderBefore, big.NewInt(5e12))) < 0,
		"the sender should pay gas for all three txs, the filtered one included")
}

// testRunDelayedMessageFilterBatch checks a delayed batch whose filtered tx isn't the first.
func testRunDelayedMessageFilterBatch(env *systest.Env) {
	sub := startTransactionFilterer(env)
	for _, name := range []string{"FilteredUser", "User1", "User2", "Sender"} {
		env.L2.Info.GenerateAccount(name)
	}
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
	filtered := env.L2.Info.GetAddress("FilteredUser")
	user1 := env.L2.Info.GetAddress("User1")
	user2 := env.L2.Info.GetAddress("User2")
	filteredBefore := env.L2.BalanceAt(filtered)
	user1Before := env.L2.BalanceAt(user1)
	user2Before := env.L2.BalanceAt(user2)

	env.L2.SetFilteredAddresses(filtered)
	amount := big.NewInt(1e15)
	tx1 := env.L2.Info.PrepareTx("Sender", "User1", env.L2.Info.TransferGas, amount, nil)
	tx2 := env.L2.Info.PrepareTx("Sender", "FilteredUser", env.L2.Info.TransferGas, amount, nil)
	tx3 := env.L2.Info.PrepareTx("Sender", "User2", env.L2.Info.TransferGas, amount, nil)
	postDelayedBatch(env, tx1, tx2, tx3)
	env.L1.WaitForDelayBlocks()
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{tx2.Hash()})

	env.EqualBig(filteredBefore, env.L2.BalanceAt(filtered), "filtered user while halted")
	env.EqualBig(user1Before, env.L2.BalanceAt(user1), "the whole batch should wait, user 1 included")
	env.EqualBig(user2Before, env.L2.BalanceAt(user2), "user 2 while halted")

	env.Require(sub.SetSequencerClient(nil, env.L2.Client))
	env.L2.WaitForDelayedSequencerResume()
	env.Equal(types.ReceiptStatusSuccessful, env.L2.WaitForReceipt(tx1.Hash()).Status, "tx1")
	env.Equal(types.ReceiptStatusFailed, env.L2.WaitForReceipt(tx2.Hash()).Status, "the filtered tx2 should fail")
	env.Equal(types.ReceiptStatusSuccessful, env.L2.WaitForReceipt(tx3.Hash()).Status, "tx3")

	env.EqualBig(new(big.Int).Add(user1Before, amount), env.L2.BalanceAt(user1), "user 1 after resume")
	env.EqualBig(filteredBefore, env.L2.BalanceAt(filtered), "tx2 should not move funds")
	env.EqualBig(new(big.Int).Add(user2Before, amount), env.L2.BalanceAt(user2), "user 2 after resume")
}

func testRunDelayedMessageFilterNonFilteredPasses(env *systest.Env) {
	env.L2.Info.GenerateAccount("FilteredUser")
	env.L2.Info.GenerateAccount("NormalUser")
	env.L2.Info.GenerateAccount("Sender")
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
	normal := env.L2.Info.GetAddress("NormalUser")
	normalBefore := env.L2.BalanceAt(normal)

	env.L2.SetFilteredAddresses(env.L2.Info.GetAddress("FilteredUser"))
	env.SendSignedTxViaL1(env.L2.Info.PrepareTx("Sender", "NormalUser", env.L2.Info.TransferGas, big.NewInt(1e12), nil))

	_, waiting := env.L2.Internals().Exec.WaitingForFilteredTx(nil)
	env.False(waiting, "the delayed sequencer should not halt on a tx that touches no filtered address")
	env.EqualBig(new(big.Int).Add(normalBefore, big.NewInt(1e12)), env.L2.BalanceAt(normal), "normal user")
}

// delayedCall is how a delayed contract call reaches the filtered address.
type delayedCall int

const (
	delayedCallTarget delayedCall = iota
	delayedStaticcallTarget
	delayedCreate
	delayedCreate2
	delayedSelfdestruct
)

// testRunDelayedMessageFilter checks that a delayed contract call whose inner
// operation touches a filtered address halts the delayed sequencer, then runs as a no-op.
func testRunDelayedMessageFilter(c delayedCall) systest.Scenario {
	return func(env *systest.Env) {
		sub := startTransactionFilterer(env)
		env.L2.Info.GenerateAccount("Sender")
		env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
		auth := env.L2.TransactOpts("Owner")
		callerAddr, caller := deployAddressFilterTest(env, &auth)
		callerABI, err := localgen.AddressFilterTestMetaData.GetAbi()
		env.Require(err)

		var filtered common.Address
		var data []byte
		switch c {
		case delayedCallTarget:
			filtered, _ = deployAddressFilterTest(env, &auth)
			data, err = callerABI.Pack("callTarget", filtered)
		case delayedStaticcallTarget:
			filtered, _ = deployAddressFilterTest(env, &auth)
			data, err = callerABI.Pack("staticcallTargetInTx", filtered)
		case delayedCreate:
			var nonce uint64
			nonce, err = env.L2.Client.NonceAt(env.Ctx, callerAddr, nil)
			env.Require(err)
			filtered = crypto.CreateAddress(callerAddr, nonce)
			data, err = callerABI.Pack("createContract")
		case delayedCreate2:
			salt := [32]byte{1, 2, 3}
			filtered, err = caller.ComputeCreate2Address(env.L2.CallOpts(), salt)
			env.Require(err)
			data, err = callerABI.Pack("create2Contract", salt)
		case delayedSelfdestruct:
			env.L2.Info.GenerateAccount("FilteredBeneficiary")
			filtered = env.L2.Info.GetAddress("FilteredBeneficiary")
			data, err = callerABI.Pack("selfDestructTo", filtered)
		}
		env.Require(err)

		env.L2.SetFilteredAddresses(filtered)
		delayedTx := env.L2.Info.PrepareTxTo("Sender", &callerAddr, 500_000, common.Big0, data)
		env.PostSignedTxToDelayedInbox(delayedTx)
		env.L1.WaitForDelayBlocks()
		env.L2.WaitForDelayedSequencerHalt([]common.Hash{delayedTx.Hash()})

		env.Require(sub.SetSequencerClient(nil, env.L2.Client))
		env.L2.WaitForDelayedSequencerResume()
		receipt := env.L2.WaitForReceipt(delayedTx.Hash())
		env.Equal(types.ReceiptStatusFailed, receipt.Status, "a bypassed tx should fail")
		env.Empty(receipt.Logs, "a bypassed tx should not execute, so it emits no events")
	}
}

// testRunDelayedMessageFilterTxHashesUpdateOnchainFilter checks that the halt drops a
// hash once it's in the onchain filter, while the rest of the batch keeps it halted.
func testRunDelayedMessageFilterTxHashesUpdateOnchainFilter(env *systest.Env) {
	addFilterer(env)
	env.L2.Info.GenerateAccount("FilteredUser1")
	env.L2.Info.GenerateAccount("FilteredUser2")
	env.L2.Info.GenerateAccount("Sender")
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))

	env.L2.SetFilteredAddresses(env.L2.Info.GetAddress("FilteredUser1"), env.L2.Info.GetAddress("FilteredUser2"))
	tx1 := env.L2.Info.PrepareTx("Sender", "FilteredUser1", env.L2.Info.TransferGas, big.NewInt(1e15), nil)
	tx2 := env.L2.Info.PrepareTx("Sender", "FilteredUser2", env.L2.Info.TransferGas, big.NewInt(1e15), nil)
	postDelayedBatch(env, tx1, tx2)
	env.L1.WaitForDelayBlocks()
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{tx1.Hash(), tx2.Hash()})

	env.L2.AddFilteredTransaction("Filterer", tx1.Hash())
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{tx2.Hash()})

	env.L2.AddFilteredTransaction("Filterer", tx2.Hash())
	env.L2.WaitForDelayedSequencerResume()
	env.Equal(types.ReceiptStatusFailed, env.L2.WaitForReceipt(tx1.Hash()).Status, "tx1")
	env.Equal(types.ReceiptStatusFailed, env.L2.WaitForReceipt(tx2.Hash()).Status, "tx2")
}

// testRunDelayedMessageFilterTxHashesUpdateAddressSetChange checks that the halt drops
// a hash once its address leaves the filtered set.
func testRunDelayedMessageFilterTxHashesUpdateAddressSetChange(env *systest.Env) {
	env.L2.Info.GenerateAccount("User1")
	env.L2.Info.GenerateAccount("User2")
	env.L2.Info.GenerateAccount("Sender")
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
	user1 := env.L2.Info.GetAddress("User1")
	user2 := env.L2.Info.GetAddress("User2")
	user1Before := env.L2.BalanceAt(user1)
	user2Before := env.L2.BalanceAt(user2)

	env.L2.SetFilteredAddresses(user1, user2)
	amount := big.NewInt(1e15)
	tx1 := env.L2.Info.PrepareTx("Sender", "User1", env.L2.Info.TransferGas, amount, nil)
	tx2 := env.L2.Info.PrepareTx("Sender", "User2", env.L2.Info.TransferGas, amount, nil)
	postDelayedBatch(env, tx1, tx2)
	env.L1.WaitForDelayBlocks()
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{tx1.Hash(), tx2.Hash()})

	env.L2.SetFilteredAddresses(user2)
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{tx2.Hash()})

	env.L2.SetFilteredAddresses()
	env.L2.WaitForDelayedSequencerResume()
	env.Equal(types.ReceiptStatusSuccessful, env.L2.WaitForReceipt(tx1.Hash()).Status, "tx1")
	env.Equal(types.ReceiptStatusSuccessful, env.L2.WaitForReceipt(tx2.Hash()).Status, "tx2")
	env.EqualBig(new(big.Int).Add(user1Before, amount), env.L2.BalanceAt(user1), "user 1, no longer filtered")
	env.EqualBig(new(big.Int).Add(user2Before, amount), env.L2.BalanceAt(user2), "user 2, no longer filtered")
}

// testRunFilteredArbitrumDepositTx checks that a filtered deposit's funds go to the
// network fee account, the default filtered funds recipient.
func testRunFilteredArbitrumDepositTx(env *systest.Env) {
	addFilterer(env)
	// depositEth credits msg.sender on L2 for an EOA.
	depositor := env.L1.Info.GetAddress("Faucet")
	networkFeeAccount, err := systest.Bind(env.L2, precompilesgen.NewArbOwnerPublic, types.ArbOwnerPublicAddress).
		GetNetworkFeeAccount(env.L2.CallOpts())
	env.Require(err)

	env.L2.SetFilteredAddresses(depositor)
	depositorBefore := env.L2.BalanceAt(depositor)
	networkFeeBefore := env.L2.BalanceAt(networkFeeAccount)

	amount := big.NewInt(1e16)
	opts := env.L1.TransactOpts("Faucet")
	opts.Value = amount
	l1Receipt := env.L1.Succeeds(env.L1.DelayedInbox().DepositEth439370b1(&opts))
	deposit := env.LookupL2Tx(l1Receipt)
	env.L1.WaitForDelayBlocks()
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{deposit.Hash()})

	env.L2.AddFilteredTransaction("Filterer", deposit.Hash())
	env.L2.WaitForDelayedSequencerResume()
	env.Equal(types.ReceiptStatusFailed, env.L2.WaitForReceipt(deposit.Hash()).Status, "a filtered deposit should fail")

	env.EqualBig(depositorBefore, env.L2.BalanceAt(depositor), "the filtered depositor should not receive the deposit")
	networkFeeAfter := env.L2.BalanceAt(networkFeeAccount)
	env.True(networkFeeAfter.Cmp(new(big.Int).Add(networkFeeBefore, amount)) >= 0,
		"the network fee account should gain at least the deposit: before %v, after %v", networkFeeBefore, networkFeeAfter)
}

// testRunDelayedMessageFilterAliasedSender checks that the filter sees the original L1
// sender of an unsigned delayed tx, not only its L2 alias.
func testRunDelayedMessageFilterAliasedSender(env *systest.Env) {
	l1Sender := env.L1.Info.GetAddress("User")
	aliased := arbosutil.RemapL1Address(l1Sender)
	env.L2.Send(env.L2.Info.PrepareTxTo("Owner", &aliased, env.L2.Info.TransferGas, big.NewInt(1e18), nil))
	env.L2.Info.GenerateAccount("Recipient")
	recipient := env.L2.Info.GetAddress("Recipient")
	recipientBefore := env.L2.BalanceAt(recipient)

	// Sanctions lists hold original addresses, not their aliases.
	env.L2.SetFilteredAddresses(l1Sender)
	nonce, err := env.L2.Client.NonceAt(env.Ctx, aliased, nil)
	env.Require(err)
	// The unsigned tx the node derives from the delayed message, for its hash.
	unsignedTx := types.NewTx(&types.ArbitrumUnsignedTx{
		ChainId:   env.L2.ChainID(),
		From:      aliased,
		Nonce:     nonce,
		GasFeeCap: env.L2.Info.GasPrice,
		Gas:       env.L2.Info.TransferGas,
		To:        &recipient,
		Value:     big.NewInt(1e12),
	})
	opts := env.L1.TransactOpts("User")
	env.L1.Succeeds(env.L1.DelayedInbox().SendUnsignedTransaction(&opts,
		arbmath.UintToBig(unsignedTx.Gas()), unsignedTx.GasFeeCap(), arbmath.UintToBig(unsignedTx.Nonce()),
		recipient, unsignedTx.Value(), nil))
	env.L1.WaitForDelayBlocks()
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{unsignedTx.Hash()})

	env.EqualBig(recipientBefore, env.L2.BalanceAt(recipient), "the recipient should not receive funds from a filtered sender")
}
