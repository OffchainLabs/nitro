// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package retryables

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
)

var delayedTxTests = []systest.Scenario{
	systest.Test(testRunDepositETH, systest.WithL1(), systest.WithPostHook(checkBlocksByNumber)),
	systest.Test(testRunArbitrumContractTx, withSetup()...),
	systest.Test(testRunL1FundedUnsignedTransaction, systest.WithL1()),
}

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
	traceEveryBlock(env)
}

// fundAliasedFaucet deploys Simple and funds the L1 Faucet's aliased L2
// address, which pays for an L2 call the L1 Faucet sends through the inbox.
func fundAliasedFaucet(env *systest.Env) (aliased, simpleAddr common.Address, checkCalls []byte) {
	aliased = util.RemapL1Address(env.L1.Info.GetAddress("Faucet"))
	tx := env.L2.Info.PrepareTxTo("Faucet", &aliased, env.L2.Info.TransferGas, big.NewInt(1e18), nil)
	env.L2.SendTx(tx)
	env.L2.EnsureTxSucceeded(tx)

	simpleAddr, _ = deploySimple(env, env.L2.TransactOpts("Faucet"))
	simpleABI, err := localgen.SimpleMetaData.GetAbi()
	env.Require(err)
	checkCalls, err = simpleABI.Pack("checkCalls", true, true, false, false, false, false)
	env.Require(err)
	return aliased, simpleAddr, checkCalls
}

func testRunArbitrumContractTx(env *systest.Env) {
	setup(env)
	_, simpleAddr, data := fundAliasedFaucet(env)

	opts := env.L1.TransactOpts("Faucet")
	l1tx, err := env.L1.DelayedInbox().SendContractTransaction(
		&opts,
		arbmath.UintToBig(1e6),
		arbmath.BigMulByUint(env.L2.Info.GasPrice, 2),
		simpleAddr,
		common.Big0,
		data,
	)
	env.Require(err, "SendContractTransaction")
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)
	env.L1.WaitForDelayBlocks()
	env.L2.EnsureTxSucceeded(env.LookupL2Tx(l1Receipt))
	traceEveryBlock(env)
}

func testRunL1FundedUnsignedTransaction(env *systest.Env) {
	aliased, simpleAddr, data := fundAliasedFaucet(env)
	nonce, err := env.L2.Client.NonceAt(env.Ctx, aliased, nil)
	env.Require(err, "NonceAt")
	unsignedTx := types.NewTx(&types.ArbitrumUnsignedTx{
		ChainId:   env.L2.Info.Signer.ChainID(),
		From:      aliased,
		Nonce:     nonce,
		GasFeeCap: env.L2.Info.GasPrice,
		Gas:       1e6,
		To:        &simpleAddr,
		Value:     common.Big0,
		Data:      data,
	})

	opts := env.L1.TransactOpts("Faucet")
	l1tx, err := env.L1.DelayedInbox().SendUnsignedTransaction(
		&opts,
		arbmath.UintToBig(unsignedTx.Gas()),
		unsignedTx.GasFeeCap(),
		arbmath.UintToBig(unsignedTx.Nonce()),
		*unsignedTx.To(),
		unsignedTx.Value(),
		unsignedTx.Data(),
	)
	env.Require(err, "SendUnsignedTransaction")
	env.L1.EnsureTxSucceeded(l1tx)
	env.L1.WaitForDelayBlocks()
	env.L2.EnsureTxSucceeded(unsignedTx)
	traceEveryBlock(env)
}
