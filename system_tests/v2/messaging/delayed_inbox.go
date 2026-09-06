// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package messaging holds L1-backed tests: delayed inbox, deposits, bridging.
package messaging

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var delayedInboxTests = []systest.Scenario{
	systest.Test(testRunDelayInboxSimple, systest.WithL1()),
	systest.Test(testRunDelayInboxBatch, systest.WithL1()),
	// FinalizeDistance=1 matches v1. Any value below WaitForDelayBlocks's 30
	// mined blocks works: the sequencer builds one L2 block per delayed
	// message however many it releases at once.
	systest.Test(testRunDelayedMessagesSequencedInOrder, systest.WithL1(),
		systest.WithNodeConfigOverride(func(c *arbnode.Config) { c.DelayedSequencer.FinalizeDistance = 1 })),
	systest.Test(testRunDepositETH, systest.WithL1()),
}

func testRunDelayInboxSimple(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")

	delayedTx := env.L2.Info.PrepareTx("Owner", "User2", 50001, big.NewInt(1e6), nil)
	env.SendSignedTxViaL1(delayedTx)

	bal := env.L2.BalanceAt(env.L2.Info.GetAddress("User2"))
	env.EqualBig(big.NewInt(1e6), bal, "unexpected balance after delayed-inbox transfer")
}

// testRunDelayInboxBatch posts several signed L2 txs through the delayed inbox
// in one L1 message and checks they all land.
func testRunDelayInboxBatch(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	user2 := env.L2.Info.GetAddress("User2")

	var txes types.Transactions
	for range 3 {
		txes = append(txes, env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, big.NewInt(1e12), nil))
	}
	receipts := env.SendSignedTxBatchViaL1(txes)
	env.Len(receipts, 3, "batched delayed tx receipts")
	env.EqualBig(big.NewInt(3e12), env.L2.BalanceAt(user2), "balance after batched delayed txs")
}

// Unlike testRunDelayInboxBatch, each message is posted separately, so the
// sequencer decides the order rather than the caller.
func testRunDelayedMessagesSequencedInOrder(env *systest.Env) {
	const numMsgs = 5
	transferEach := big.NewInt(1e12)

	env.L2.Info.GenerateAccount("Sender")
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))

	txs := make(types.Transactions, numMsgs)
	recipients := make([]common.Address, numMsgs)
	for i := range numMsgs {
		name := fmt.Sprintf("DelayedRecipient%d", i)
		env.L2.Info.GenerateAccount(name)
		recipients[i] = env.L2.Info.GetAddress(name)
		txs[i] = env.L2.Info.PrepareTx("Sender", name, env.L2.Info.TransferGas, transferEach, nil)
		env.PostSignedTxToDelayedInbox(txs[i])
	}

	env.L1.WaitForDelayBlocks()

	prevBlock := uint64(0)
	for i, tx := range txs {
		block := env.L2.EnsureTxSucceeded(tx).BlockNumber.Uint64()
		env.True(block > prevBlock, "delayed message %d sequenced in block %d, not after block %d", i, block, prevBlock)
		prevBlock = block
		env.EqualBig(transferEach, env.L2.BalanceAt(recipients[i]), "balance of delayed recipient %d", i)
	}
}

// Migrated from system_tests/retryable_test.go::TestDepositETH (without the
// flat-call-tracer tail)
func testRunDepositETH(env *systest.Env) {
	// Deposit from L1 "User" (untouched on L2) so the credit can't overflow
	// uint256 like the near-max Faucet would.
	txOpts := env.L1.TransactOpts("User")
	txOpts.Value = big.NewInt(13)

	// EOA deposits credit the sender un-aliased; same address on L1/L2.
	depositTarget := txOpts.From
	oldBalance, err := env.L2.Client.BalanceAt(env.Ctx, depositTarget, nil)
	env.Require(err, "L2 BalanceAt")

	l1tx, err := env.L1.DelayedInbox().DepositEth439370b1(&txOpts)
	env.Require(err, "DepositEth")
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)

	env.L1.WaitForDelayBlocks()
	l2Receipt := env.L2.EnsureTxSucceeded(env.LookupL2Tx(l1Receipt))

	newBalance, err := env.L2.Client.BalanceAt(env.Ctx, depositTarget, l2Receipt.BlockNumber)
	env.Require(err, "L2 BalanceAt")
	env.EqualBig(txOpts.Value, new(big.Int).Sub(newBalance, oldBalance), "unexpected deposited amount")
}
