// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbtest

import (
	"context"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/arbitrum_types"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/execution/gethexec"
)

func TestSequencerPause(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false)
	cleanup := builder.Build(t)
	defer cleanup()

	const numUsers = 100

	prechecker, ok := builder.L2.ExecNode.TxPublisher.(*gethexec.TxPreChecker)
	if !ok {
		t.Error("prechecker not found on node")
	}
	sequencer, ok := prechecker.TransactionPublisher.(*gethexec.Sequencer)
	if !ok {
		t.Error("sequencer not found on node")
	}

	var users []string

	for num := 0; num < numUsers; num++ {
		userName := fmt.Sprintf("My_User_%d", num)
		builder.L2Info.GenerateAccount(userName)
		users = append(users, userName)
	}

	for _, userName := range users {
		tx := builder.L2Info.PrepareTx("Owner", userName, builder.L2Info.TransferGas, big.NewInt(1e16), nil)
		err := builder.L2.Client.SendTransaction(ctx, tx)
		Require(t, err)
		_, err = builder.L2.EnsureTxSucceeded(tx)
		Require(t, err)
	}

	sequencer.Pause()

	var txs types.Transactions

	for _, userName := range users {
		tx := builder.L2Info.PrepareTx(userName, "Owner", builder.L2Info.TransferGas, big.NewInt(2), nil)
		txs = append(txs, tx)
	}

	for _, tx := range txs {
		go func(ptx *types.Transaction) {
			_, err := sequencer.PublishTransaction(ctx, ptx, arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtBlockPersisted})
			Require(t, err)
		}(tx)
	}

	_, err := builder.L2.EnsureTxSucceededWithTimeout(txs[0], time.Second)
	if err == nil {
		t.Error("tx passed while sequencer paused")
	}

	sequencer.Activate()

	for _, tx := range txs {
		_, err := builder.L2.EnsureTxSucceeded(tx)
		Require(t, err)
	}
}

// TestSequencerPauseDelayedMessage covers Activate releasing a delayed message, not the in-turn
// check: triggerSequencing skips StartSequencing entirely while the node is paused.
func TestSequencerPauseDelayedMessage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true)
	builder.nodeConfig.DelayedSequencer.Enable = true
	builder.nodeConfig.DelayedSequencer.FinalizeDistance = 1
	cleanup := builder.Build(t)
	defer cleanup()

	builder.L2Info.GenerateAccount("DelayedRecipient")
	tx := builder.L2Info.PrepareTx("Owner", "DelayedRecipient", builder.L2Info.TransferGas, big.NewInt(1e12), nil)

	builder.L2.ExecNode.Pause()

	// The delayed sequencer has no coordinator to consult here, so it enqueues the message
	// whether or not the node is paused.
	txHash, _ := sendDelayedTx(t, ctx, builder, tx)
	advanceL1ForDelayed(t, ctx, builder)

	if _, err := builder.L2.EnsureTxSucceededWithTimeout(tx, 2*time.Second); err == nil {
		t.Error("delayed message was sequenced while the sequencer was paused")
	}

	builder.L2.ExecNode.Activate()

	receipt, err := WaitForTx(ctx, builder.L2.Client, txHash, 15*time.Second)
	Require(t, err)
	if receipt.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("delayed message receipt status = %d, want success", receipt.Status)
	}
	balance, err := builder.L2.Client.BalanceAt(ctx, builder.L2Info.GetAddress("DelayedRecipient"), nil)
	Require(t, err)
	if balance.Cmp(big.NewInt(1e12)) != 0 {
		t.Fatalf("DelayedRecipient balance = %s, want 1e12", balance)
	}
}
