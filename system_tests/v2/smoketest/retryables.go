// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package smoketest

import (
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/arbos/retryables"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var retryableTests = []systest.Scenario{
	// Pinned below ArbOS 30: only there does a zero-value transfer from a
	// destructed account re-create it as a zombie.
	systest.Test(testRunRetryableFailingRedeemsSameBlock, systest.WithL1(), systest.WithArbOS(params.ArbosVersion_20)),
}

// A zombie count recorded for an address in one transaction must not influence
// empty-account deletion for that address in a later transaction of the same
// block. Every failing retry of a zero-callvalue ticket re-creates the escrow
// account (as a zombie once the escrow was destructed earlier in the block) and
// then touches it when the callvalue is returned, so the escrow ends each retry
// deleted. This holds for the third retry in a block just as for the first.
func testRunRetryableFailingRedeemsSameBlock(env *systest.Env) {
	ownerOpts := env.L2.TransactOpts("Owner")
	simpleAddr, deployTx, _, err := localgen.DeploySimple(&ownerOpts, env.L2.Client)
	env.Require(err, "DeploySimple")
	env.L2.EnsureTxSucceeded(deployTx)
	simpleABI, err := localgen.SimpleMetaData.GetAbi()
	env.Require(err, "Simple ABI")

	env.L2.Info.GenerateAccount("Beneficiary")
	beneficiary := env.L2.Info.GetAddress("Beneficiary")
	submitOpts := env.L1.TransactOpts("User")
	submitOpts.Value = big.NewInt(params.Ether)
	l1tx, err := env.L1.DelayedInbox().CreateRetryableTicket(
		&submitOpts,
		simpleAddr,
		common.Big0,
		big.NewInt(1e16),
		beneficiary,
		beneficiary,
		big.NewInt(1e6),
		big.NewInt(l2pricing.InitialBaseFeeWei*2),
		simpleABI.Methods["pleaseRevert"].ID,
	)
	env.Require(err, "CreateRetryableTicket")
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)
	env.L1.WaitForDelayBlocks()
	submitReceipt := env.L2.EnsureTxSucceeded(env.LookupL2Tx(l1Receipt))
	env.Len(submitReceipt.Logs, 2, "retryable submission logs")
	ticketId := submitReceipt.Logs[0].Topics[1]
	autoRedeem := retryReceipt(env, submitReceipt.Logs[1].Topics[2])
	env.Equal(types.ReceiptStatusFailed, autoRedeem.Status, "auto redeem of a reverting ticket must fail")

	arbRetryableABI, err := precompilesgen.ArbRetryableTxMetaData.GetAbi()
	env.Require(err, "ArbRetryableTx ABI")
	redeemCalldata, err := arbRetryableABI.Pack("redeem", ticketId)
	env.Require(err, "pack redeem")
	var redeems types.Transactions
	for _, name := range []string{"Redeemer1", "Redeemer2", "Redeemer3"} {
		env.L2.Info.GenerateAccount(name)
		env.L2.TransferBalance("Owner", name, big.NewInt(params.Ether))
		redeems = append(redeems, env.L2.Info.PrepareTxTo(name, &types.ArbRetryableTxAddress, 1e7, nil, redeemCalldata))
	}

	// One delayed-inbox message carrying all redeems yields one L2 block that
	// holds every redeem together with its scheduled retry.
	redeemReceipts := env.SendSignedTxBatchViaL1(redeems)
	blockNumber := redeemReceipts[0].BlockNumber
	for i, redeemReceipt := range redeemReceipts {
		env.EqualBig(blockNumber, redeemReceipt.BlockNumber, "redeem %d block", i)
		env.NotEmpty(redeemReceipt.Logs, "redeem %d logs", i)
		retry := retryReceipt(env, redeemReceipt.Logs[0].Topics[2])
		env.Equal(types.ReceiptStatusFailed, retry.Status, "retry %d of a reverting ticket must fail", i)
		env.EqualBig(blockNumber, retry.BlockNumber, "retry %d block", i)
	}

	arbRetryableTx, err := precompilesgen.NewArbRetryableTx(types.ArbRetryableTxAddress, env.L2.Client)
	env.Require(err, "NewArbRetryableTx")
	_, err = arbRetryableTx.GetTimeout(&bind.CallOpts{Context: env.Ctx}, ticketId)
	env.Require(err, "ticket must survive failed redeems")

	header := env.L2.HeaderByNumber(blockNumber)
	statedb, err := env.L2.ExecNode.ArbInterface.BlockChain().StateAt(header.Root, header.Number, header.Time)
	env.Require(err, "StateAt")
	escrow := retryables.RetryableEscrowAddress(ticketId)
	env.True(!statedb.Exist(escrow), "escrow account %v must be deleted after the last failed retry in the block", escrow)
}

// retryReceipt fetches the receipt of a retry tx scheduled by a redeem or
// submission that has already been confirmed in the same block.
func retryReceipt(env *systest.Env, retryTxHash common.Hash) *types.Receipt {
	receipt, err := env.L2.Client.TransactionReceipt(env.Ctx, retryTxHash)
	env.Require(err, "retry receipt %v", retryTxHash)
	return receipt
}
