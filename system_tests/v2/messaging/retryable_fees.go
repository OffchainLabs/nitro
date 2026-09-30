// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package messaging

import (
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/arbos/retryables"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

var retryableFeeTests = []systest.Scenario{
	// Below ArbOS 11 the infra fee account receives nothing from retryables.
	systest.Test(testRunSubmissionGasCosts, withSetup(systest.MinArbOS(params.ArbosVersion_11))...),
	// Below ArbOS 6 elevateBaseFee raises the base fee past the test info's gas price.
	// Validation requires the hash scheme, so the path-scheme registrations skip it.
	systest.Test(testRunSubmitManyRetryableFailThenRetry, withSetup(
		systest.MinArbOS(params.ArbosVersion_6),
		systest.WithStateScheme(systest.StateSchemeHash),
		systest.WithValidation(),
	)...),
	systest.Test(testRunSubmitManyRetryableFailThenRetry, withSetup(
		systest.Named("SubmitManyRetryableFailThenRetryPathScheme"),
		systest.MinArbOS(params.ArbosVersion_6),
		systest.WithStateScheme(systest.StateSchemePath),
	)...),
	systest.Test(testRunRetryableSubmissionAndRedeemFees, withSetup(
		systest.MinArbOS(params.ArbosVersion_11),
		systest.WithStateScheme(systest.StateSchemeHash),
		systest.WithValidation(),
	)...),
	systest.Test(testRunRetryableSubmissionAndRedeemFees, withSetup(
		systest.Named("RetryableSubmissionAndRedeemFeesPathScheme"),
		systest.MinArbOS(params.ArbosVersion_11),
		systest.WithStateScheme(systest.StateSchemePath),
	)...),
}

// feeAccounts points the infra and network fee accounts at fresh addresses.
// Their balance changes are then only what the scenario paid.
func feeAccounts(env *systest.Env) (infra, network common.Address) {
	env.L2.Info.GenerateAccount("InfraFee")
	env.L2.Info.GenerateAccount("NetworkFee")
	infra = env.L2.Info.GetAddress("InfraFee")
	network = env.L2.Info.GetAddress("NetworkFee")

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	ownerOpts := env.L2.TransactOpts("Owner")
	tx, err := arbOwner.SetNetworkFeeAccount(&ownerOpts, network)
	env.Require(err, "SetNetworkFeeAccount")
	env.L2.EnsureTxSucceeded(tx)
	tx, err = arbOwner.SetInfraFeeAccount(&ownerOpts, infra)
	env.Require(err, "SetInfraFeeAccount")
	env.L2.EnsureTxSucceeded(tx)
	return infra, network
}

// elevateBaseFee raises the L2 base fee by burning gas past the speed limit.
func elevateBaseFee(env *systest.Env) {
	arbosTestABI, err := precompilesgen.ArbosTestMetaData.GetAbi()
	env.Require(err)
	burnAmount := gethexec.ConfigDefault.RPC.RPCGasCap
	burnTarget := uint64(5 * l2pricing.InitialSpeedLimitPerSecondV6 * l2pricing.InitialBacklogTolerance)
	data, err := arbosTestABI.Pack("burnArbGas", arbmath.UintToBig(burnAmount-env.L2.Info.TransferGas))
	env.Require(err)
	faucet := env.L2.Info.GetInfoWithPrivKey("Faucet")
	for range (burnTarget + burnAmount) / burnAmount {
		// PrepareTxTo's fixed fee cap falls below the base fee these burns raise.
		tx := env.L2.Info.SignTxAs("Faucet", &types.DynamicFeeTx{
			To:        &types.ArbosTestAddress,
			Gas:       burnAmount,
			GasTipCap: new(big.Int).Set(env.L2.Info.GasPrice),
			GasFeeCap: arbmath.BigMulByUint(env.L2.HeaderByNumber(nil).BaseFee, 2),
			Nonce:     faucet.Nonce.Add(1) - 1,
			Data:      data,
		})
		env.L2.SendTx(tx)
		env.L2.EnsureTxSucceeded(tx)
	}
}

func balanceChangeAt(env *systest.Env, addr common.Address, block *big.Int) *big.Int {
	before := env.L2.BalanceAtBlock(addr, arbmath.BigSub(block, common.Big1))
	return arbmath.BigSub(env.L2.BalanceAtBlock(addr, block), before)
}

func testRunSubmissionGasCosts(env *systest.Env) {
	setup(env)
	infraFeeAddr, networkFeeAddr := feeAccounts(env)
	elevateBaseFee(env)

	env.L2.Info.GenerateAccount("Refund")
	env.L2.Info.GenerateAccount("Receive")
	faucet := util.RemapL1Address(env.L1.Info.GetAddress("Faucet"))
	beneficiary := env.L2.Info.GetAddress("Beneficiary")
	feeRefund := env.L2.Info.GetAddress("Refund")
	receive := env.L2.Info.GetAddress("Receive")

	fundsBefore := env.L2.BalanceAt(faucet)
	infraBefore := env.L2.BalanceAt(infraFeeAddr)
	networkBefore := env.L2.BalanceAt(networkFeeAddr)

	usefulGas := params.TxGas
	excessGasLimit := uint64(808)
	maxSubmissionFee := big.NewInt(1e14)
	// Empty call data burns only the intrinsic cost.
	retryableGas := arbmath.UintToBig(usefulGas + excessGasLimit)
	callValue := big.NewInt(1e4)
	gasFeeCap := big.NewInt(l2pricing.InitialBaseFeeWei * 2)

	l1Opts := env.L1.TransactOpts("Faucet")
	l1Opts.Value = arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12))
	l1tx, err := env.L1.DelayedInbox().CreateRetryableTicket(
		&l1Opts,
		receive,
		callValue,
		maxSubmissionFee,
		feeRefund,
		beneficiary,
		retryableGas,
		gasFeeCap,
		[]byte{},
	)
	env.Require(err, "CreateRetryableTicket")
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)
	env.L1.WaitForDelayBlocks()

	submissionReceipt := env.L2.EnsureTxSucceeded(env.LookupL2Tx(l1Receipt))
	env.Len(submissionReceipt.Logs, 2, "submission logs")
	redeemReceipt := env.L2.WaitForReceipt(submissionReceipt.Logs[1].Topics[2])
	env.Equal(types.ReceiptStatusSuccessful, redeemReceipt.Status, "auto-redeem status")

	l2BaseFee := env.L2.HeaderByNumber(redeemReceipt.BlockNumber).BaseFee
	excessGasPrice := arbmath.BigSub(gasFeeCap, l2BaseFee)
	excessWei := arbmath.BigMulByUint(l2BaseFee, excessGasLimit)
	excessWei.Add(excessWei, arbmath.BigMul(excessGasPrice, retryableGas))

	env.EqualBig(callValue, env.L2.BalanceAt(receive), "the receiver gets the call value")
	env.EqualBig(common.Big0, env.L2.BalanceAt(beneficiary), "the beneficiary gets nothing")
	env.EqualBig(arbmath.BigAdd(excessWei, maxSubmissionFee), env.L2.BalanceAt(feeRefund),
		"the fee refund address gets the excess gas and the submission fee")

	// The Faucet pays for the gas, the submission fee, and the call value. It is
	// credited the deposit.
	expectedChange := arbmath.BigMul(gasFeeCap, retryableGas)
	expectedChange = arbmath.BigSub(expectedChange, l1Opts.Value)
	expectedChange = arbmath.BigAdd(expectedChange, maxSubmissionFee)
	expectedChange = arbmath.BigAdd(expectedChange, callValue)
	env.EqualBig(expectedChange, arbmath.BigSub(fundsBefore, env.L2.BalanceAt(faucet)), "Faucet balance change")

	arbGasInfo, err := precompilesgen.NewArbGasInfo(types.ArbGasInfoAddress, env.L2.Client)
	env.Require(err)
	minimumBaseFee, err := arbGasInfo.GetMinimumGasPrice(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	expectedFee := arbmath.BigMulByUint(l2BaseFee, usefulGas)
	expectedInfraFee := arbmath.BigMulByUint(minimumBaseFee, usefulGas)
	env.EqualBig(expectedInfraFee, arbmath.BigSub(env.L2.BalanceAt(infraFeeAddr), infraBefore), "infra fee")
	env.EqualBig(arbmath.BigSub(expectedFee, expectedInfraFee), arbmath.BigSub(env.L2.BalanceAt(networkFeeAddr), networkBefore),
		"network fee")
}

func testRunSubmitManyRetryableFailThenRetry(env *systest.Env) {
	setup(env)
	elevateBaseFee(env)

	env.L2.Info.GenerateAccount("Refund")
	env.L2.Info.GenerateAccount("Receive")
	beneficiary := env.L2.Info.GetAddress("Beneficiary")
	feeRefund := env.L2.Info.GetAddress("Refund")
	receive := env.L2.Info.GetAddress("Receive")
	callValue := big.NewInt(1e4)

	_, simple := deploySimple(env, env.L2.TransactOpts("Owner"))

	const count = 50
	l1Opts := env.L1.TransactOpts("Faucet")
	l1Opts.Value = arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12))
	l1Receipts := make([]*types.Receipt, count)
	for i := range count {
		// No auto-redeem is scheduled for 100 gas, which is below the intrinsic cost.
		l1tx, err := env.L1.DelayedInbox().CreateRetryableTicket(
			&l1Opts,
			receive,
			callValue,
			big.NewInt(1e14),
			feeRefund,
			beneficiary,
			big.NewInt(100),
			big.NewInt(l2pricing.InitialBaseFeeWei*2),
			[]byte{},
		)
		env.Require(err, "CreateRetryableTicket %d", i)
		l1Receipts[i] = env.L1.EnsureTxSucceeded(l1tx)
	}
	env.L1.WaitForDelayBlocks()

	ticketIDs := make([][32]byte, count)
	for i, l1Receipt := range l1Receipts {
		receipt := env.L2.EnsureTxSucceeded(env.LookupL2Tx(l1Receipt))
		env.Len(receipt.Logs, 1, "submission %d logs", i)
		ticketIDs[i] = receipt.Logs[0].Topics[1]
	}

	var addressesToCreate []common.Address
	for range count {
		addressesToCreate = append(addressesToCreate, testhelpers.RandomAddress())
	}
	faucetOpts := env.L2.TransactOpts("Faucet")
	faucetOpts.GasLimit = 1e8
	faucetOpts.Value = big.NewInt(int64(len(addressesToCreate)))
	tx, err := simple.RedeemAllAndCreateAddresses(&faucetOpts, ticketIDs, addressesToCreate)
	env.Require(err, "RedeemAllAndCreateAddresses")
	receipt := env.L2.EnsureTxSucceeded(tx)
	redemptionL2Gas := receipt.GasUsed - receipt.GasUsedForL1
	env.True(redemptionL2Gas <= 1_000_000_000, "manual retryable redemption used %d L2 gas", redemptionL2Gas)

	counter, err := simple.Counter(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.Equal(uint64(count), counter, "Simple counter after the redeems")
	env.EqualBig(arbmath.BigMulByUint(callValue, count), env.L2.BalanceAt(receive), "the receiver gets every call value")
	env.EqualBig(common.Big0, env.L2.BalanceAt(beneficiary), "the beneficiary gets nothing")
}

func testRunRetryableSubmissionAndRedeemFees(env *systest.Env) {
	setup(env)
	infraFeeAddr, networkFeeAddr := feeAccounts(env)
	simpleAddr, simple := deploySimple(env, env.L2.TransactOpts("Owner"))
	simpleABI, err := localgen.SimpleMetaData.GetAbi()
	env.Require(err)

	elevateBaseFee(env)

	beneficiary := env.L2.Info.GetAddress("Beneficiary")
	l1Opts := env.L1.TransactOpts("Faucet")
	l1Opts.Value = arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12))
	baseFee := env.L2.HeaderByNumber(nil).BaseFee
	l1tx, err := env.L1.DelayedInbox().CreateRetryableTicket(
		&l1Opts,
		simpleAddr,
		common.Big0,
		big.NewInt(1e16),
		beneficiary,
		beneficiary,
		arbmath.UintToBig(retryableGasNoCompute),
		arbmath.BigMulByUint(baseFee, 2),
		simpleABI.Methods["incrementRedeem"].ID,
	)
	env.Require(err, "CreateRetryableTicket")
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)

	elevateBaseFee(env)
	env.L1.WaitForDelayBlocks()
	elevateBaseFee(env)

	submissionTxOuter := env.LookupL2Tx(l1Receipt)
	submissionReceipt := env.L2.EnsureTxSucceeded(submissionTxOuter)
	env.Len(submissionReceipt.Logs, 2, "submission logs")
	ticketID := submissionReceipt.Logs[0].Topics[1]
	autoRedeemReceipt := env.L2.WaitForReceipt(submissionReceipt.Logs[1].Topics[2])
	env.Equal(types.ReceiptStatusFailed, autoRedeemReceipt.Status, "auto-redeem status")

	faucetOpts := env.L2.TransactOpts("Faucet")
	arbRetryableTx, err := precompilesgen.NewArbRetryableTx(types.ArbRetryableTxAddress, env.L2.Client)
	env.Require(err)
	tx, err := arbRetryableTx.Redeem(&faucetOpts, ticketID)
	env.Require(err, "Redeem")
	redeemReceipt := env.L2.EnsureTxSucceeded(tx)
	env.Len(redeemReceipt.Logs, 1, "redeem logs")
	retryTxID := redeemReceipt.Logs[0].Topics[2]
	retryReceipt := env.L2.WaitForReceipt(retryTxID)
	env.Equal(types.ReceiptStatusSuccessful, retryReceipt.Status, "retry status")

	counter, err := simple.Counter(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.Equal(uint64(1), counter, "Simple counter after the retry")
	env.Len(retryReceipt.Logs, 1, "retry logs")
	parsed, err := simple.ParseRedeemedEvent(*retryReceipt.Logs[0])
	env.Require(err)
	env.Equal(util.RemapL1Address(l1Opts.From), parsed.Caller, "Redeemed caller")
	env.Equal(faucetOpts.From, parsed.Redeemer, "Redeemed redeemer")

	infraSubmissionFee := balanceChangeAt(env, infraFeeAddr, submissionReceipt.BlockNumber)
	networkSubmissionFee := balanceChangeAt(env, networkFeeAddr, submissionReceipt.BlockNumber)
	infraRedeemFee := balanceChangeAt(env, infraFeeAddr, retryReceipt.BlockNumber)
	networkRedeemFee := balanceChangeAt(env, networkFeeAddr, retryReceipt.BlockNumber)

	arbGasInfo, err := precompilesgen.NewArbGasInfo(types.ArbGasInfoAddress, env.L2.Client)
	env.Require(err)
	minimumBaseFee, err := arbGasInfo.GetMinimumGasPrice(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)

	submissionBaseFee := env.L2.HeaderByNumber(submissionReceipt.BlockNumber).BaseFee
	submissionTx, ok := submissionTxOuter.GetInner().(*types.ArbitrumSubmitRetryableTx)
	env.True(ok, "the submission's inner tx is a %T", submissionTxOuter.GetInner())
	retryableSubmissionFee := retryables.RetryableSubmissionFee(len(submissionTx.RetryData), submissionTx.L1BaseFee)
	expectedSubmissionFee := arbmath.BigMulByUint(submissionBaseFee, autoRedeemReceipt.GasUsed)
	expectedInfraSubmissionFee := arbmath.BigMulByUint(minimumBaseFee, autoRedeemReceipt.GasUsed)
	expectedNetworkSubmissionFee := arbmath.BigAdd(
		arbmath.BigSub(expectedSubmissionFee, expectedInfraSubmissionFee),
		retryableSubmissionFee,
	)

	retryTxOuter, _, err := env.L2.Client.TransactionByHash(env.Ctx, retryTxID)
	env.Require(err)
	retryTx, ok := retryTxOuter.GetInner().(*types.ArbitrumRetryTx)
	env.True(ok, "the retry's inner tx is a %T", retryTxOuter.GetInner())
	redeemBaseFee := env.L2.HeaderByNumber(redeemReceipt.BlockNumber).BaseFee
	redeemGasUsed := redeemReceipt.GasUsed - redeemReceipt.GasUsedForL1 - retryTx.Gas + retryReceipt.GasUsed
	expectedRedeemFee := arbmath.BigMulByUint(redeemBaseFee, redeemGasUsed)
	expectedInfraRedeemFee := arbmath.BigMulByUint(minimumBaseFee, redeemGasUsed)

	env.EqualBig(expectedInfraSubmissionFee, infraSubmissionFee, "infra fee paid by the submission and auto-redeem")
	env.EqualBig(expectedNetworkSubmissionFee, networkSubmissionFee, "network fee paid by the submission and auto-redeem")
	env.EqualBig(expectedInfraRedeemFee, infraRedeemFee, "infra fee paid by the redeem and retry")
	env.EqualBig(arbmath.BigSub(expectedRedeemFee, expectedInfraRedeemFee), networkRedeemFee,
		"network fee paid by the redeem and retry")
}
