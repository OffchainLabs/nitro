// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// race detection makes things slow and miss timeouts
//go:build !race

package arbtest

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/solgen/go/bridge_legacy_gen"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/node_interfacegen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	legacystaker "github.com/offchainlabs/nitro/staker/legacy"
)

// TestWithdrawalNormalConfirmation exercises the ordinary (non-fast-confirm)
// withdrawal path end to end: an L2->L1 send via ArbSys, an assertion created
// and confirmed by the legacy staker after the test confirmation period
// (20 L1 blocks), and the outbox proof executed on the L1 outbox contract.
func TestWithdrawalNormalConfirmation(t *testing.T) {
	ctx, cancelCtx := context.WithCancel(context.Background())
	defer cancelCtx()
	builder, stakerA, cleanupBuilder, cleanupBackgroundTx := setupLegacyStaker(ctx, t, false)
	defer cleanupBuilder()
	defer cleanupBackgroundTx()

	// Withdraw ETH from L2 to L1.
	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, builder.L2.Client)
	Require(t, err)
	authL2 := builder.L2Info.GetDefaultTransactOpts("User", ctx)
	withdrawAmount := big.NewInt(1000)
	authL2.Value = withdrawAmount
	builder.L1Info.GenerateAccount("Receiver")
	receiver := builder.L1Info.GetAddress("Receiver")
	tx, err := arbSys.WithdrawEth(&authL2, receiver)
	Require(t, err, "ArbSys failed")
	receipt, err := builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)

	executeWithdrawalWhenConfirmed(t, ctx, builder, stakerA, receipt)
	if builder.L1.GetBalance(t, receiver).Cmp(withdrawAmount) != 0 {
		Fatal(t, "Withdrawal failed")
	}
}

// TestWithdrawalExecutesL1Calldata sends an L2->L1 message that CALLS an L1
// contract (rather than a plain ETH transfer) and executes it through the
// outbox after ordinary confirmation, asserting the target contract's state
// changed. This exercises outbox->contract execution under the L1's gas rules
// (repriced by EIP-8037/8038/2780 on Amsterdam).
func TestWithdrawalExecutesL1Calldata(t *testing.T) {
	ctx, cancelCtx := context.WithCancel(context.Background())
	defer cancelCtx()
	builder, stakerA, cleanupBuilder, cleanupBackgroundTx := setupLegacyStaker(ctx, t, false)
	defer cleanupBuilder()
	defer cleanupBackgroundTx()

	// Deploy the target contract on the L1.
	l1auth := builder.L1Info.GetDefaultTransactOpts("Faucet", ctx)
	simpleAddr, simple := builder.L1.DeploySimple(t, l1auth)
	counterBefore, err := simple.Counter(&bind.CallOpts{})
	Require(t, err)

	// L2->L1 message carrying calldata: Simple.increment() on the L1.
	simpleAbi, err := localgen.SimpleMetaData.GetAbi()
	Require(t, err)
	incrementCalldata, err := simpleAbi.Pack("increment")
	Require(t, err)
	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, builder.L2.Client)
	Require(t, err)
	authL2 := builder.L2Info.GetDefaultTransactOpts("User", ctx)
	tx, err := arbSys.SendTxToL1(&authL2, simpleAddr, incrementCalldata)
	Require(t, err, "ArbSys sendTxToL1 failed")
	receipt, err := builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)

	executeWithdrawalWhenConfirmed(t, ctx, builder, stakerA, receipt)
	counterAfter, err := simple.Counter(&bind.CallOpts{})
	Require(t, err)
	if counterAfter != counterBefore+1 {
		Fatal(t, "L1 contract call via outbox did not execute: counter", counterAfter, "want", counterBefore+1)
	}
}

// executeWithdrawalWhenConfirmed parses the L2ToL1Tx event from the given L2
// receipt, builds the outbox proof, drives the legacy staker and the L1
// forward until the containing assertion is confirmed the ordinary way, then
// executes the message on the L1 outbox and asserts the executed event.
func executeWithdrawalWhenConfirmed(t *testing.T, ctx context.Context, builder *NodeBuilder, stakerA *legacystaker.Staker, receipt *types.Receipt) {
	t.Helper()
	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, builder.L2.Client)
	Require(t, err)
	arbSysAbi, err := precompilesgen.ArbSysMetaData.GetAbi()
	Require(t, err, "failed to get abi")
	withdrawTopic := arbSysAbi.Events["L2ToL1Tx"].ID
	var parsedLog *precompilesgen.ArbSysL2ToL1Tx
	for _, l := range receipt.Logs {
		if l.Topics[0] == withdrawTopic {
			parsedLog, err = arbSys.ParseL2ToL1Tx(*l)
			Require(t, err, "Failed to parse log")
			break
		}
	}
	if parsedLog == nil {
		Fatal(t, "Withdraw event not found in logs")
	}

	merkleState, err := arbSys.SendMerkleTreeState(&bind.CallOpts{})
	Require(t, err, "could not get merkle root")
	nodeInterface, err := node_interfacegen.NewNodeInterface(types.NodeInterfaceAddress, builder.L2.Client)
	Require(t, err)
	outboxProof, err := nodeInterface.ConstructOutboxProof(
		&bind.CallOpts{}, merkleState.Size.Uint64(), parsedLog.Position.Uint64(),
	)
	Require(t, err)

	bridgeBinding, err := bridge_legacy_gen.NewBridge(builder.L1Info.GetAddress("Bridge"), builder.L1.Client)
	Require(t, err)
	outboxAddress, err := bridgeBinding.AllowedOutboxList(&bind.CallOpts{}, big.NewInt(0))
	Require(t, err)
	outboxBinding, err := bridge_legacy_gen.NewOutbox(outboxAddress, builder.L1.Client)
	Require(t, err)

	// Normal confirmation: keep the staker acting and the L1 advancing until
	// the assertion containing the withdrawal is confirmed and its send root
	// reaches the outbox, at which point executing the proof succeeds.
	// Execution attempts revert (at gas estimation) until then.
	authL1 := builder.L1Info.GetDefaultTransactOpts("User", ctx)
	deadline := time.Now().Add(4 * time.Minute)
	var execTx *types.Transaction
	for {
		if time.Now().After(deadline) {
			Fatal(t, "Withdrawal was not confirmed and executable within the deadline")
		}
		tx, err := stakerA.Act(ctx)
		Require(t, err)
		if tx != nil {
			_, err = builder.L1.EnsureTxSucceeded(tx)
			Require(t, err)
		}
		AdvanceL1(t, ctx, builder.L1.Client, builder.L1Info, 5)
		execTx, err = outboxBinding.ExecuteTransaction(&authL1, outboxProof.Proof, parsedLog.Position, parsedLog.Caller, parsedLog.Destination, parsedLog.ArbBlockNum, parsedLog.EthBlockNum, parsedLog.Timestamp, parsedLog.Callvalue, parsedLog.Data)
		if err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	execReceipt, err := builder.L1.EnsureTxSucceeded(execTx)
	Require(t, err)

	ouboxAbi, err := bridge_legacy_gen.AbsOutboxMetaData.GetAbi()
	Require(t, err, "failed to get abi")
	outBoxTransactionExecutedTopic := ouboxAbi.Events["OutBoxTransactionExecuted"].ID
	foundExec := false
	for _, execLog := range execReceipt.Logs {
		if execLog.Topics[0] == outBoxTransactionExecutedTopic {
			foundExec = true
			break
		}
	}
	if !foundExec {
		Fatal(t, "Execution event not found in logs")
	}
}
