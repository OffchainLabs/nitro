// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gas

import (
	"math/big"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
)

var multiGasRefundTests = []systest.Scenario{
	systest.Test(testRunMultiGasRefundArbOS60Refunds, systest.WithArbOS(params.ArbosVersion_60)),
	systest.Test(testRunMultiGasRefundArbOS60StylusBurnGasFail, systest.WithArbOS(params.ArbosVersion_60)),
	systest.Test(testRunMultiGasRefundArbOS60CalldataFloor, systest.WithArbOS(params.ArbosVersion_60)),
	// The redeem scenario needs the L1 only to feed the delayed inbox. The batch
	// poster's posting reports are sequenced as their own L2 blocks, and the
	// scenario requires no block between the base fee raise and the user
	// transaction, so the poster stays off.
	systest.Test(testRunMultiGasRefundArbOS60Redeem,
		systest.WithArbOS(params.ArbosVersion_60),
		systest.WithL1(),
		systest.WithNodeConfigOverride(func(c *arbnode.Config) { c.BatchPoster.Enable = false })),
	systest.Test(testRunMultiGasRefundArbOS61DoesNotRefund, systest.WithArbOS(params.ArbosVersion_61)),
}

// On a legacy-priced chain with no multi-gas constraints, ArbOS 60 pays a
// multi-gas refund whenever the base fee falls: the transaction is charged at
// the header base fee, but the refund is priced at the state base fee, which
// the start-of-block internal tx has already advanced to the next block's
// value. ArbOS 61 pays that refund only when multi-gas constraints are
// configured, so it never fires here.
//
// Both behaviors are consensus rules of live chains. A node that skipped the
// ArbOS 60 refund, or paid it at ArbOS 61, would diverge from them.
func testRunMultiGasRefundArbOS60Refunds(env *systest.Env) {
	result := runMultiGasRefundTransfer(env)
	expectedRefund := result.refundFor(result.receipt.GasUsed)
	env.True(expectedRefund.Sign() > 0, "scenario must produce a refund")
	env.EqualBig(expectedRefund, result.refund, "refund %v, want %v", result.refund, expectedRefund)
}

func testRunMultiGasRefundArbOS61DoesNotRefund(env *systest.Env) {
	result := runMultiGasRefundTransfer(env)
	expectedRefund := result.refundFor(result.receipt.GasUsed)
	env.True(expectedRefund.Sign() > 0, "scenario must produce a refund at ArbOS 60")
	env.Zero(result.refund.Sign(), "unexpected refund %v", result.refund)
}

// At ArbOS 60, a Stylus frame that runs out of gas while paying its memory
// and program init costs is left out of the multi-gas total, so the sender
// is refunded the gas the frame drained, priced at the state base fee, on top
// of the refund for the base fee drop. Only a frame with no Stylus ancestor
// counts, so an EVM contract forwards a tiny amount of gas to the program: the
// inner call fails before any WASM runs and the outer transaction succeeds.
func testRunMultiGasRefundArbOS60StylusBurnGasFail(env *systest.Env) {
	// Far below the program's init cost, so BurnGas fails and drains the frame.
	const forwardGas = 1000

	userAddr := newMultiGasRefundUser(env)
	stylusProgram := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	trampoline := env.L2.DeployCode("Owner", program.New().
		Call(uint256.NewInt(forwardGas), stylusProgram, 0, 0, 0, 0, 0).
		Op(vm.STOP).
		Bytes())

	// The gas limit must also cover the L1 poster cost in L2 gas, which the
	// raised base fee only lowers; the padding absorbs a parent-chain price
	// update between estimate and inclusion.
	gas := env.L2.EstimateGas(ethereum.CallMsg{From: userAddr, To: &trampoline})
	result := runMultiGasRefund(env, trampoline, gas+gas/5, nil)
	drainedRefund := arbmath.BigMulByUint(result.stateBaseFee, forwardGas)
	env.True(drainedRefund.Sign() > 0, "the drained gas must be worth refunding")
	expectedRefund := arbmath.BigAdd(result.refundFor(result.receipt.GasUsed), drainedRefund)
	env.EqualBig(expectedRefund, result.refund, "refund %v, want %v", result.refund, expectedRefund)
}

// At ArbOS 60, a transaction charged the EIP-7623 calldata floor has a
// multi-gas total of the floor plus the EIP-3529 refund rather than the gas
// it executed, so the refund for the base fee drop covers the gas the receipt
// reports.
func testRunMultiGasRefundArbOS60CalldataFloor(env *systest.Env) {
	userAddr := newMultiGasRefundUser(env)
	enableCalldataFloor(env)

	// Zero bytes cost one token each, so the floor exceeds the intrinsic gas.
	data := make([]byte, 4000)
	floorGas := params.TxGas + params.TxCostFloorPerToken*uint64(len(data))
	result := runMultiGasRefund(env, userAddr, 2*floorGas, data)
	env.Equal(floorGas, result.receipt.GasUsed, "the transaction must be charged the calldata floor")
	expectedRefund := result.refundFor(result.receipt.GasUsed)
	env.True(expectedRefund.Sign() > 0, "scenario must produce a refund")
	env.EqualBig(expectedRefund, result.refund, "refund %v, want %v", result.refund, expectedRefund)
}

// At ArbOS 60, a retry pays its multi-gas refund to the redeemer. The retry is
// charged at its fee cap, which a redeem sets to the header base fee of the
// block that runs both, and the refund is the retry's gas priced at the
// difference to the state base fee. A manual redeem puts no bound on the
// refund, so none of it falls through to the ticket's sender.
func testRunMultiGasRefundArbOS60Redeem(env *systest.Env) {
	newMultiGasRefundUser(env)
	ticketId := createUnredeemedTicket(env)

	arbRetryableABI, err := precompilesgen.ArbRetryableTxMetaData.GetAbi()
	env.Require(err, "ArbRetryableTx ABI")
	redeemCalldata, err := arbRetryableABI.Pack("redeem", ticketId)
	env.Require(err, "pack redeem")
	result := runMultiGasRefund(env, types.ArbRetryableTxAddress, 10_000_000, redeemCalldata)

	redeemReceipt := result.receipt
	env.Len(redeemReceipt.Logs, 1, "redeem logs")
	retryTxHash := redeemReceipt.Logs[0].Topics[2]
	retryTx, _, err := env.L2.Client.TransactionByHash(env.Ctx, retryTxHash)
	env.Require(err, "retry tx %v", retryTxHash)
	retryReceipt, err := env.L2.Client.TransactionReceipt(env.Ctx, retryTxHash)
	env.Require(err, "retry receipt %v", retryTxHash)
	env.Equal(types.ReceiptStatusSuccessful, retryReceipt.Status, "the retry must succeed")
	env.EqualBig(redeemReceipt.BlockNumber, retryReceipt.BlockNumber, "the retry must run in the redeem's block")

	// The redeemer also gets back the redeem's own refund for the base fee drop
	// and the donated gas the retry left unused, priced at the header base fee.
	unusedGasRefund := arbmath.BigMulByUint(result.headerBaseFee, retryTx.Gas()-retryReceipt.GasUsed)
	retryRefund := arbmath.BigSub(result.refund, arbmath.BigAdd(result.refundFor(redeemReceipt.GasUsed), unusedGasRefund))
	expectedRefund := result.refundFor(retryReceipt.GasUsed)
	env.True(expectedRefund.Sign() > 0, "scenario must produce a refund")
	env.EqualBig(expectedRefund, retryRefund, "retry refund %v, want %v", retryRefund, expectedRefund)
}

// multiGasRefundResult describes a transaction sent in the first block after
// the base fee was raised, where ArbOS 60 pays a multi-gas refund.
type multiGasRefundResult struct {
	receipt       *types.Receipt
	headerBaseFee *big.Int
	stateBaseFee  *big.Int
	// refund is what the sender received back on top of paying gas used at
	// the header base fee.
	refund *big.Int
}

// refundFor is the refund ArbOS 60 pays for the base fee drop on gas.
func (r *multiGasRefundResult) refundFor(gas uint64) *big.Int {
	return arbmath.BigMulByUint(arbmath.BigSub(r.headerBaseFee, r.stateBaseFee), gas)
}

// runMultiGasRefundTransfer runs the refund scenario with a self-transfer.
func runMultiGasRefundTransfer(env *systest.Env) *multiGasRefundResult {
	userAddr := newMultiGasRefundUser(env)
	return runMultiGasRefund(env, userAddr, env.L2.Info.TransferGas, nil)
}

// newMultiGasRefundUser creates and funds the account that sends the
// refunded transaction.
func newMultiGasRefundUser(env *systest.Env) common.Address {
	env.L2.Info.GenerateAccount("User")
	env.L2.TransferBalance("Owner", "User", big.NewInt(params.Ether))
	return env.L2.Info.GetAddress("User")
}

// enableCalldataFloor turns on the EIP-7623 calldata floor, which ArbOS
// applies only when the chain owner enables the calldata price increase, and
// removes the L1 poster cost from every transaction's gas so a transaction
// can fall below the floor.
func enableCalldataFloor(env *systest.Env) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err, "NewArbOwner")
	ownerAuth := env.L2.TransactOpts("Owner")
	tx, err := arbOwner.SetCalldataPriceIncrease(&ownerAuth, true)
	env.Require(err, "SetCalldataPriceIncrease")
	env.L2.EnsureTxSucceeded(tx)
	tx, err = arbOwner.SetL1PricePerUnit(&ownerAuth, common.Big0)
	env.Require(err, "SetL1PricePerUnit")
	env.L2.EnsureTxSucceeded(tx)
}

// createUnredeemedTicket submits a retryable ticket through the delayed inbox
// with too little gas for an automatic redeem and returns its id. The retry
// is a plain transfer to the beneficiary.
func createUnredeemedTicket(env *systest.Env) common.Hash {
	env.L2.Info.GenerateAccount("Beneficiary")
	beneficiary := env.L2.Info.GetAddress("Beneficiary")
	submitOpts := env.L1.TransactOpts("User")
	submitOpts.Value = big.NewInt(params.Ether)
	l1tx, err := env.L1.DelayedInbox().CreateRetryableTicket(
		&submitOpts,
		beneficiary,
		common.Big0,
		big.NewInt(1e16),
		beneficiary,
		beneficiary,
		common.Big0,
		common.Big0,
		nil,
	)
	env.Require(err, "CreateRetryableTicket")
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)
	env.L1.WaitForDelayBlocks()
	submitTx := env.LookupL2Tx(l1Receipt)
	submitReceipt := env.L2.EnsureTxSucceeded(submitTx)
	env.Len(submitReceipt.Logs, 1, "a submission without a redeem logs only the ticket creation")
	return submitTx.Hash()
}

// runMultiGasRefund raises the base fee, sends a call to `to` from the user
// created by newMultiGasRefundUser in the first block that carries the raised
// fee, and returns the refund the user received alongside the base fees that
// determine it.
func runMultiGasRefund(env *systest.Env, to common.Address, gas uint64, data []byte) *multiGasRefundResult {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err, "NewArbOwner")
	ownerAuth := env.L2.TransactOpts("Owner")
	userAddr := env.L2.Info.GetAddress("User")

	// The refund is paid by the network fee account, which must be able to cover it.
	feeAccount := networkFeeAccount(env)
	fundTx := env.L2.Info.PrepareTxTo("Owner", &feeAccount, env.L2.Info.TransferGas, big.NewInt(params.Ether), nil)
	env.L2.SendTx(fundTx)
	env.L2.EnsureTxSucceeded(fundTx)

	// Raise the base fee. The next block's header carries the raised value, while
	// the block's internal tx drops the state base fee back to the minimum.
	raisedBaseFee := arbmath.BigMulByUint(chainBaseFee(env), 2)
	tx, err := arbOwner.SetL2BaseFee(&ownerAuth, raisedBaseFee)
	env.Require(err, "SetL2BaseFee")
	env.L2.EnsureTxSucceeded(tx)

	// A zero tip makes the sender pay exactly the header base fee per gas.
	balanceBefore := env.L2.BalanceAt(userAddr)
	template := env.L2.Info.PrepareTxTo("User", &to, gas, nil, data)
	userTx := env.L2.Info.SignTxAs("User", &types.DynamicFeeTx{
		To:        template.To(),
		Gas:       template.Gas(),
		GasTipCap: big.NewInt(0),
		GasFeeCap: arbmath.BigMulByUint(raisedBaseFee, 2),
		Value:     template.Value(),
		Data:      template.Data(),
		Nonce:     template.Nonce(),
	})
	receipt := env.L2.SendWaitTestTransactions([]*types.Transaction{userTx})[0]
	balanceAfter := env.L2.BalanceAt(userAddr)

	headerBaseFee := env.L2.HeaderByNumber(receipt.BlockNumber).BaseFee
	env.EqualBig(raisedBaseFee, headerBaseFee, "the transaction must land in the first block after the base fee was raised")
	env.EqualBig(headerBaseFee, receipt.EffectiveGasPrice, "the sender must be charged at the header base fee")

	// The state base fee during the transaction is what the following block's
	// header carries.
	env.L2.AdvanceBlocks(1)
	stateBaseFee := env.L2.HeaderByNumber(arbmath.BigAddByUint(receipt.BlockNumber, 1)).BaseFee
	env.True(stateBaseFee.Cmp(headerBaseFee) < 0, "the state base fee must be below the header base fee")

	charged := arbmath.BigMulByUint(headerBaseFee, receipt.GasUsed)
	paid := arbmath.BigSub(balanceBefore, balanceAfter)
	return &multiGasRefundResult{
		receipt:       receipt,
		headerBaseFee: headerBaseFee,
		stateBaseFee:  stateBaseFee,
		refund:        arbmath.BigSub(charged, paid),
	}
}
