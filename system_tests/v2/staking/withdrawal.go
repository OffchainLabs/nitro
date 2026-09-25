// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package staking holds scenarios whose subject is assertion confirmation and
// the L2-to-L1 outbox.
package staking

import (
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/node_interfacegen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/solgen/go/rollupgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var withdrawalTests = []systest.Scenario{
	systest.Test(testRunWithdrawalNormalConfirmation, systest.WithStakingValidation()),
	systest.Test(testRunWithdrawalExecutesL1Calldata, systest.WithStakingValidation()),
}

// testRunWithdrawalNormalConfirmation asserts that ETH sent to L1 through ArbSys
// reaches the receiver once the containing assertion confirms and the proof is
// executed on the outbox.
func testRunWithdrawalNormalConfirmation(env *systest.Env) {
	stopBackgroundTxs := startBackgroundTxs(env)
	defer stopBackgroundTxs()

	// The outbox pays a withdrawal out of the bridge's balance, which only
	// deposits put there. On a chain that has never bridged, execution reverts
	// with BridgeCallFailed however sound the proof is.
	depositEth(env, big.NewInt(params.Ether))

	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, env.L2.Client)
	env.Require(err, "NewArbSys")

	env.L1.Info.GenerateAccount("Receiver")
	receiver := env.L1.Info.GetAddress("Receiver")
	withdrawAmount := big.NewInt(1000)

	auth := env.L2.TransactOpts("Owner")
	auth.Value = withdrawAmount
	tx, err := arbSys.WithdrawEth(&auth, receiver)
	env.Require(err, "WithdrawEth")
	receipt := env.L2.EnsureTxSucceeded(tx)

	executeWithdrawalWhenConfirmed(env, receipt)

	env.EqualBig(withdrawAmount, env.L1.BalanceAt(receiver), "receiver balance on L1")
}

// testRunWithdrawalExecutesL1Calldata asserts that an L2-to-L1 message carrying
// calldata calls its L1 target when the outbox executes it. The L1 gas rules
// Amsterdam reprices (EIP-8037, EIP-8038, EIP-2780) apply to that call.
func testRunWithdrawalExecutesL1Calldata(env *systest.Env) {
	stopBackgroundTxs := startBackgroundTxs(env)
	defer stopBackgroundTxs()

	l1Auth := env.L1.TransactOpts("User")
	simpleAddr, deployTx, simple, err := localgen.DeploySimple(&l1Auth, env.L1.Client)
	env.Require(err, "DeploySimple")
	env.L1.EnsureTxSucceeded(deployTx)
	counterBefore, err := simple.Counter(&bind.CallOpts{Context: env.Ctx})
	env.Require(err, "Counter")

	simpleAbi, err := localgen.SimpleMetaData.GetAbi()
	env.Require(err, "Simple abi")
	incrementCalldata, err := simpleAbi.Pack("increment")
	env.Require(err, "pack increment")

	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, env.L2.Client)
	env.Require(err, "NewArbSys")
	auth := env.L2.TransactOpts("Owner")
	tx, err := arbSys.SendTxToL1(&auth, simpleAddr, incrementCalldata)
	env.Require(err, "SendTxToL1")
	receipt := env.L2.EnsureTxSucceeded(tx)

	executeWithdrawalWhenConfirmed(env, receipt)

	counterAfter, err := simple.Counter(&bind.CallOpts{Context: env.Ctx})
	env.Require(err, "Counter")
	env.Equal(counterBefore+1, counterAfter, "L1 counter after the outbox executed the call")
}

// executeWithdrawalWhenConfirmed proves the L2ToL1Tx in receipt, waits for the
// assertion holding it to confirm, and executes it on the outbox. Execution
// reverts at gas estimation until that assertion's send root reaches the outbox.
func executeWithdrawalWhenConfirmed(env *systest.Env, receipt *types.Receipt) {
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, env.L2.Client)
	env.Require(err, "NewArbSys")
	arbSysAbi, err := precompilesgen.ArbSysMetaData.GetAbi()
	env.Require(err, "ArbSys abi")
	withdrawTopic := arbSysAbi.Events["L2ToL1Tx"].ID

	var send *precompilesgen.ArbSysL2ToL1Tx
	for _, l := range receipt.Logs {
		if l.Topics[0] != withdrawTopic {
			continue
		}
		send, err = arbSys.ParseL2ToL1Tx(*l)
		env.Require(err, "ParseL2ToL1Tx")
		break
	}
	env.NotNil(send, "the L2 receipt carries no L2ToL1Tx event")

	merkleState, err := arbSys.SendMerkleTreeState(callOpts)
	env.Require(err, "SendMerkleTreeState")
	nodeInterface, err := node_interfacegen.NewNodeInterface(types.NodeInterfaceAddress, env.L2.Client)
	env.Require(err, "NewNodeInterface")
	proof, err := nodeInterface.ConstructOutboxProof(callOpts, merkleState.Size.Uint64(), send.Position.Uint64())
	env.Require(err, "ConstructOutboxProof")

	outbox := bindOutbox(env)
	l1Auth := env.L1.TransactOpts("User")
	var execTx *types.Transaction
	lastErr := ""
	env.WaitForL1State("the assertion holding the withdrawal to confirm", func() bool {
		execTx, err = outbox.ExecuteTransaction(&l1Auth, proof.Proof, send.Position, send.Caller,
			send.Destination, send.ArbBlockNum, send.EthBlockNum, send.Timestamp, send.Callvalue, send.Data)
		// Until the send root reaches the outbox this reverts at gas estimation.
		// Logging each new reason distinguishes that from a malformed proof.
		if err != nil && err.Error() != lastErr {
			lastErr = err.Error()
			env.Logf("outbox execute not ready: %v", err)
		}
		return err == nil
	})
	execReceipt := env.L1.EnsureTxSucceeded(execTx)

	outboxAbi, err := bridgegen.AbsOutboxMetaData.GetAbi()
	env.Require(err, "Outbox abi")
	executedTopic := outboxAbi.Events["OutBoxTransactionExecuted"].ID
	executed := false
	for _, l := range execReceipt.Logs {
		if l.Topics[0] == executedTopic {
			executed = true
			break
		}
	}
	env.True(executed, "the outbox tx emitted no OutBoxTransactionExecuted event")
}

// depositEth moves amount from L1 into the bridge, crediting the sender on L2.
func depositEth(env *systest.Env, amount *big.Int) {
	txOpts := env.L1.TransactOpts("User")
	txOpts.Value = amount
	tx, err := env.L1.DelayedInbox().DepositEth439370b1(&txOpts)
	env.Require(err, "DepositEth")
	receipt := env.L1.EnsureTxSucceeded(tx)
	env.L1.WaitForDelayBlocks()
	env.L2.EnsureTxSucceeded(env.LookupL2Tx(receipt))
}

func bindOutbox(env *systest.Env) *bridgegen.Outbox {
	addr, err := bindRollup(env).Outbox(&bind.CallOpts{Context: env.Ctx})
	env.Require(err, "Outbox")
	outbox, err := bridgegen.NewOutbox(addr, env.L1.Client)
	env.Require(err, "NewOutbox")
	return outbox
}

// bindRollup binds the rollup the staking follower posts assertions to.
func bindRollup(env *systest.Env) *rollupgen.RollupUserLogic {
	rollup, err := rollupgen.NewRollupUserLogic(env.L2.Consensus.DeployInfo.Rollup, env.L1.Client)
	env.Require(err, "NewRollupUserLogic")
	return rollup
}
