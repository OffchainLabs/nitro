// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package retryables holds retryable ticket tests: submission, redemption,
// expiry, and the fees each one charges.
package retryables

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/gasestimator"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbos/l1pricing"
	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/arbos/retryables"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/node_interfacegen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

var retryableTests = []systest.Scenario{
	systest.Test(testRunRetryableNoExist),
	systest.Test(testRunGetLifetime),
	systest.Test(testRunEstimateRetryableTicketWithNoFundsAndZeroGasPrice, withSetup()...),
	systest.Test(testRunSubmitRetryableImmediateSuccess, withSetup()...),
	systest.Test(testRunSubmitRetryableProcessResultGasUsed, withSetup()...),
	systest.Test(testRunSubmitRetryableEmptyEscrow, withSetup(
		systest.MatrixArbOS(params.ArbosVersion_20, params.ArbosVersion_30),
		systest.WithDBEngine(systest.DBEnginePebble),
	)...),
	systest.Test(testRunSubmitRetryableFailThenRetry, withSetup()...),
	systest.Test(testRunRetryableExpiry, withSetup()...),
	systest.Test(testRunKeepaliveAndRetryableExpiry, withSetup()...),
	systest.Test(testRunKeepaliveAndCancelRetryable, withSetup()...),
	// Below ArbOS 11 the burn transaction fails with "gas limit reached" and never lands.
	systest.Test(testRunRetryableRedeemBlockGasUsage, withSetup(systest.MinArbOS(params.ArbosVersion_11))...),
}

const noTicketErr = "execution reverted: error NoTicketWithID(): NoTicketWithID()"

// withSetup returns the options for a scenario that calls setup, followed by extra.
func withSetup(extra ...systest.TestOption) []systest.TestOption {
	return append([]systest.TestOption{systest.WithL1(), systest.WithPostHook(checkBlocksByNumber)}, extra...)
}

// setup creates the accounts the scenarios name. It also moves most of the L2
// Faucet's balance away, because a deposit could push that balance past a uint256.
func setup(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	env.L2.Info.GenerateAccount("Beneficiary")
	env.L2.Info.GenerateAccount("Burn")
	env.L2.TransferBalance("Faucet", "Burn", arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12)))
}

// checkBlocksByNumber fails unless the RPC serves every block below the head
// under its own number.
func checkBlocksByNumber(env *systest.Env) error {
	head, err := env.L2.Client.BlockNumber(env.Ctx)
	if err != nil {
		return fmt.Errorf("L2 block number: %w", err)
	}
	for number := uint64(0); number < head; number++ {
		block, err := env.L2.Client.BlockByNumber(env.Ctx, arbmath.UintToBig(number))
		if err != nil {
			return fmt.Errorf("L2 block %d of %d: %w", number, head, err)
		}
		if block.NumberU64() != number {
			return fmt.Errorf("asked for L2 block %d, got %d", number, block.NumberU64())
		}
	}
	return nil
}

// waitForReceipt waits for the receipt of a transaction known only by its hash,
// such as a retry transaction named in a log. Any error other than a missing or
// still-indexing receipt fails the scenario at once.
func waitForReceipt(env *systest.Env, hash common.Hash) *types.Receipt {
	var receipt *types.Receipt
	var err error
	env.WaitFor(fmt.Sprintf("receipt for %s", hash), func() bool {
		receipt, err = env.L2.Client.TransactionReceipt(env.Ctx, hash)
		return !errors.Is(err, ethereum.NotFound) && !systest.IsTxIndexing(err)
	})
	env.Require(err, "receipt for %s", hash)
	return receipt
}

func deploySimple(env *systest.Env, auth bind.TransactOpts) (common.Address, *localgen.Simple) {
	addr, tx, simple, err := localgen.DeploySimple(&auth, env.L2.Client)
	env.Require(err, "DeploySimple")
	env.L2.EnsureTxSucceeded(tx)
	return addr, simple
}

// retryableGasNoCompute covers a four-byte call's intrinsic cost and no more.
// An auto-redeem given only this much gas fails.
const retryableGasNoCompute = params.TxGas + params.TxDataNonZeroGasEIP2028*4

// submitFailingRetryable submits a retryable from the L1 Faucet that calls
// simple's incrementRedeem. It returns the ticket id once the auto-redeem fails.
func submitFailingRetryable(env *systest.Env, simpleAddr common.Address) common.Hash {
	simpleABI, err := localgen.SimpleMetaData.GetAbi()
	env.Require(err)
	beneficiary := env.L2.Info.GetAddress("Beneficiary")
	opts := env.L1.TransactOpts("Faucet")
	opts.Value = arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12))
	l1tx, err := env.L1.DelayedInbox().CreateRetryableTicket(
		&opts,
		simpleAddr,
		common.Big0,
		big.NewInt(1e16),
		beneficiary,
		beneficiary,
		arbmath.UintToBig(retryableGasNoCompute),
		big.NewInt(l2pricing.InitialBaseFeeWei*2),
		simpleABI.Methods["incrementRedeem"].ID,
	)
	env.Require(err, "CreateRetryableTicket")
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)
	env.L1.WaitForDelayBlocks()

	receipt := env.L2.EnsureTxSucceeded(env.LookupL2Tx(l1Receipt))
	env.Len(receipt.Logs, 2, "submission logs")
	autoRedeem := waitForReceipt(env, receipt.Logs[1].Topics[2])
	env.Equal(types.ReceiptStatusFailed, autoRedeem.Status, "auto-redeem status")
	return receipt.Logs[0].Topics[1]
}

func requireNoTicket(env *systest.Env, arbRetryableTx *precompilesgen.ArbRetryableTx, ticketID common.Hash) {
	_, err := arbRetryableTx.GetTimeout(&bind.CallOpts{Context: env.Ctx}, ticketID)
	env.NotNil(err, "GetTimeout found ticket %s", ticketID)
	env.Equal(noTicketErr, err.Error())
}

// traceEveryBlock fails if flatCallTracer errors on any block after genesis.
func traceEveryBlock(env *systest.Env) {
	head, err := env.L2.Client.BlockNumber(env.Ctx)
	env.Require(err)
	tracer := "flatCallTracer"
	for number := uint64(1); number <= head; number++ {
		var result any
		err := env.L2.Client.Client().CallContext(env.Ctx, &result, "debug_traceBlockByNumber",
			hexutil.EncodeUint64(number), &tracers.TraceConfig{Tracer: &tracer})
		env.Require(err, "trace block %d", number)
	}
}

// warpTime sequences a block timestamped advance seconds after current, or
// after L1's head when current is 0, and returns that timestamp. The message
// header is forged because the sequencer stamps blocks with the wall clock.
func warpTime(env *systest.Env, current, advance uint64) uint64 {
	l1Head := env.L1.HeaderByNumber(nil)
	if current == 0 {
		current = l1Head.Time
	}
	timestamp := current + advance
	header := &arbostypes.L1IncomingMessageHeader{
		Kind:        arbostypes.L1MessageType_L2Message,
		Poster:      l1pricing.BatchPosterAddress,
		BlockNumber: l1Head.Number.Uint64(),
		Timestamp:   timestamp,
	}
	user2 := env.L2.Info.GetAddress("User2")
	gas := env.L2.EstimateGas(ethereum.CallMsg{From: env.L2.Info.GetAddress("Faucet"), To: &user2, Value: common.Big1})
	tx := env.L2.Info.PrepareTx("Faucet", "User2", gas, common.Big1, nil)
	hooks := gethexec.MakeZeroTxSizeSequencingHooksForTesting(types.Transactions{tx}, nil, nil)
	msg, _, err := env.L2.ExecNode.ExecEngine.SequenceTransactions(header, hooks)
	env.Require(err, "SequenceTransactions")
	for _, res := range hooks.SequencedTxes() {
		env.Require(res.Err, "sequencing the time-warp tx")
	}
	env.NotNil(msg, "SequenceTransactions sequenced no message")
	env.Require(env.L2.Consensus.TxStreamer.WriteSequencedMsg(msg), "WriteSequencedMsg")
	env.Require(env.L2.ExecNode.AppendLastSequencedBlock(), "AppendLastSequencedBlock")
	return timestamp
}

func testRunRetryableNoExist(env *systest.Env) {
	arbRetryableTx, err := precompilesgen.NewArbRetryableTx(types.ArbRetryableTxAddress, env.L2.Client)
	env.Require(err)
	requireNoTicket(env, arbRetryableTx, common.Hash{})
}

func testRunGetLifetime(env *systest.Env) {
	arbRetryableTx, err := precompilesgen.NewArbRetryableTx(types.ArbRetryableTxAddress, env.L2.Client)
	env.Require(err)
	lifetime, err := arbRetryableTx.GetLifetime(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.EqualBig(big.NewInt(retryables.RetryableLifetimeSeconds), lifetime, "retryable lifetime")
}

func testRunEstimateRetryableTicketWithNoFundsAndZeroGasPrice(env *systest.Env) {
	setup(env)
	nodeInterface, err := node_interfacegen.NewNodeInterface(types.NodeInterfaceAddress, env.L2.Client)
	env.Require(err)

	beneficiary := env.L2.Info.GetAddress("Beneficiary")
	env.L2.Info.GenerateAccount("zerofunds")
	opts := env.L2.TransactOpts("zerofunds")
	opts.NoSend = true
	opts.GasMargin = 0
	opts.GasPrice = big.NewInt(0)
	_, err = nodeInterface.EstimateRetryableTicket(
		&opts,
		opts.From,
		arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12)),
		env.L2.Info.GetAddress("User2"),
		big.NewInt(1e6),
		beneficiary,
		beneficiary,
		[]byte{},
	)
	env.Require(err, "EstimateRetryableTicket")
}

func testRunSubmitRetryableImmediateSuccess(env *systest.Env) {
	setup(env)
	user2 := env.L2.Info.GetAddress("User2")
	beneficiary := env.L2.Info.GetAddress("Beneficiary")
	deposit := arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12))
	callValue := big.NewInt(1e6)
	// Four nonzero bytes push the redeem past params.TxGas.
	data := []byte{0x32, 0x42, 0x32, 0x88}

	nodeInterface, err := node_interfacegen.NewNodeInterface(types.NodeInterfaceAddress, env.L2.Client)
	env.Require(err)
	l2Opts := env.L2.TransactOpts("Faucet")
	l2Opts.NoSend = true
	l2Opts.GasMargin = 0
	tx, err := nodeInterface.EstimateRetryableTicket(&l2Opts, l2Opts.From, deposit, user2, callValue, beneficiary, beneficiary, data)
	env.Require(err, "EstimateRetryableTicket")
	estimate := tx.Gas()
	expected := params.TxGas + params.TxDataNonZeroGasEIP2028*4
	env.True(float64(estimate) <= float64(expected)*(1+gasestimator.EstimateGasErrorRatio),
		"estimated retryable ticket at %d gas, expected %d within an error ratio of %v", estimate, expected, gasestimator.EstimateGasErrorRatio)

	l1Opts := env.L1.TransactOpts("Faucet")
	l1Opts.Value = deposit
	l1tx, err := env.L1.DelayedInbox().CreateRetryableTicket(
		&l1Opts,
		user2,
		callValue,
		big.NewInt(1e16),
		beneficiary,
		beneficiary,
		arbmath.UintToBig(estimate),
		big.NewInt(l2pricing.InitialBaseFeeWei*2),
		data,
	)
	env.Require(err, "CreateRetryableTicket")
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)
	env.L1.WaitForDelayBlocks()
	env.L2.EnsureTxSucceeded(env.LookupL2Tx(l1Receipt))

	env.EqualBig(callValue, env.L2.BalanceAt(user2), "User2 balance")
	traceEveryBlock(env)
}

// testRunSubmitRetryableProcessResultGasUsed re-executes a block holding an
// ArbitrumSubmitRetryableTx through geth's Process path and checks that its
// gas used matches the header, as core.BlockValidator.ValidateState does.
func testRunSubmitRetryableProcessResultGasUsed(env *systest.Env) {
	setup(env)
	beneficiary := env.L2.Info.GetAddress("Beneficiary")
	l1Opts := env.L1.TransactOpts("Faucet")
	l1Opts.Value = arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12))
	l1tx, err := env.L1.DelayedInbox().CreateRetryableTicket(
		&l1Opts,
		env.L2.Info.GetAddress("User2"),
		big.NewInt(1e6),
		big.NewInt(1e16),
		beneficiary,
		beneficiary,
		arbmath.UintToBig(retryableGasNoCompute),
		big.NewInt(l2pricing.InitialBaseFeeWei*2),
		[]byte{0x32, 0x42, 0x32, 0x88},
	)
	env.Require(err, "CreateRetryableTicket")
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)
	env.L1.WaitForDelayBlocks()

	receipt := env.L2.EnsureTxSucceeded(env.LookupL2Tx(l1Receipt))
	env.True(receipt.GasUsed != 0, "the submit-retryable tx reported zero gas")

	bc := env.L2.ExecNode.Backend.ArbInterface().BlockChain()
	block := bc.GetBlockByHash(receipt.BlockHash)
	env.NotNil(block, "block %s not found", receipt.BlockHash)
	parent := bc.GetBlockByHash(block.ParentHash())
	env.NotNil(parent, "parent block %s not found", block.ParentHash())
	statedb, err := bc.StateAt(parent.Header())
	env.Require(err)
	res, err := bc.Processor().Process(env.Ctx, block, statedb, nil, vm.Config{}, nil)
	env.Require(err)
	env.Equal(block.GasUsed(), res.GasUsed, "ProcessResult.GasUsed against the header")
}

func testRunSubmitRetryableEmptyEscrow(env *systest.Env) {
	setup(env)
	arbosVersion := env.Spec.ArbOSVersion.UnwrapOr(0)
	user2 := env.L2.Info.GetAddress("User2")
	beneficiary := env.L2.Info.GetAddress("Beneficiary")
	deposit := arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12))
	callValue := common.Big0
	data := []byte{0x32, 0x42, 0x32, 0x88}

	nodeInterface, err := node_interfacegen.NewNodeInterface(types.NodeInterfaceAddress, env.L2.Client)
	env.Require(err)
	l2Opts := env.L2.TransactOpts("Faucet")
	l2Opts.NoSend = true
	l2Opts.GasMargin = 0
	tx, err := nodeInterface.EstimateRetryableTicket(&l2Opts, l2Opts.From, deposit, user2, callValue, beneficiary, beneficiary, data)
	env.Require(err, "EstimateRetryableTicket")

	l1Opts := env.L1.TransactOpts("Faucet")
	l1Opts.Value = deposit
	l1tx, err := env.L1.DelayedInbox().CreateRetryableTicket(
		&l1Opts,
		user2,
		callValue,
		big.NewInt(1e16),
		beneficiary,
		beneficiary,
		arbmath.UintToBig(tx.Gas()),
		big.NewInt(l2pricing.InitialBaseFeeWei*2),
		data,
	)
	env.Require(err, "CreateRetryableTicket")
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)
	env.L1.WaitForDelayBlocks()

	l2Tx := env.LookupL2Tx(l1Receipt)
	env.L2.EnsureTxSucceeded(l2Tx)
	env.EqualBig(callValue, env.L2.BalanceAt(user2), "User2 balance")

	state, err := env.L2.ExecNode.Backend.ArbInterface().BlockChain().State()
	env.Require(err)
	escrowExists := state.Exist(retryables.RetryableEscrowAddress(l2Tx.Hash()))
	env.Equal(arbosVersion < params.ArbosVersion_30, escrowExists, "escrow account existence at ArbOS %d", arbosVersion)
}

func testRunSubmitRetryableFailThenRetry(env *systest.Env) {
	setup(env)
	ownerOpts := env.L2.TransactOpts("Owner")
	simpleAddr, simple := deploySimple(env, ownerOpts)
	ticketID := submitFailingRetryable(env, simpleAddr)

	faucetOpts := env.L2.TransactOpts("Faucet")
	faucetOpts.GasLimit = 0
	faucetOpts.Value = big.NewInt(2)
	faucetOpts.NoSend = true
	_, err := simple.RedeemAllAndCreateAddresses(&faucetOpts, [][32]byte{ticketID, ticketID},
		[]common.Address{testhelpers.RandomAddress(), testhelpers.RandomAddress()})
	env.NotNil(err, "gas estimation of duplicate retryable redeems succeeded")
	env.Equal(fmt.Sprintf("retryable with ticketId: %v not found", ticketID), err.Error())

	arbRetryableTx, err := precompilesgen.NewArbRetryableTx(types.ArbRetryableTxAddress, env.L2.Client)
	env.Require(err)
	tx, err := arbRetryableTx.Redeem(&ownerOpts, ticketID)
	env.Require(err, "Redeem")
	receipt := env.L2.EnsureTxSucceeded(tx)
	redemptionL2Gas := receipt.GasUsed - receipt.GasUsedForL1
	env.True(redemptionL2Gas <= 1_000_000, "manual retryable redemption used %d L2 gas", redemptionL2Gas)

	retryReceipt := waitForReceipt(env, receipt.Logs[0].Topics[2])
	env.Equal(types.ReceiptStatusSuccessful, retryReceipt.Status, "retry status")

	counter, err := simple.Counter(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.Equal(uint64(1), counter, "Simple counter after the retry")

	env.Len(retryReceipt.Logs, 1, "retry logs")
	parsed, err := simple.ParseRedeemedEvent(*retryReceipt.Logs[0])
	env.Require(err)
	env.Equal(util.RemapL1Address(env.L1.Info.GetAddress("Faucet")), parsed.Caller, "Redeemed caller")
	env.Equal(ownerOpts.From, parsed.Redeemer, "Redeemed redeemer")
	traceEveryBlock(env)
}

func testRunRetryableExpiry(env *systest.Env) {
	setup(env)
	simpleAddr, _ := deploySimple(env, env.L2.TransactOpts("Owner"))
	ticketID := submitFailingRetryable(env, simpleAddr)

	arbRetryableTx, err := precompilesgen.NewArbRetryableTx(types.ArbRetryableTxAddress, env.L2.Client)
	env.Require(err)
	_, err = arbRetryableTx.GetTimeout(&bind.CallOpts{Context: env.Ctx}, ticketID)
	env.Require(err, "GetTimeout before expiry")

	warpTime(env, 0, retryables.RetryableLifetimeSeconds)
	requireNoTicket(env, arbRetryableTx, ticketID)
}

// keepAlive checks the ticket's beneficiary, then extends the ticket and checks
// that its timeout moved by one lifetime.
func keepAlive(env *systest.Env, arbRetryableTx *precompilesgen.ArbRetryableTx, ticketID common.Hash) {
	callOpts := &bind.CallOpts{Context: env.Ctx}
	timeoutBefore, err := arbRetryableTx.GetTimeout(callOpts, ticketID)
	env.Require(err, "GetTimeout")
	beneficiary, err := arbRetryableTx.GetBeneficiary(callOpts, ticketID)
	env.Require(err, "GetBeneficiary")
	env.Equal(env.L2.Info.GetAddress("Beneficiary"), beneficiary, "ticket beneficiary")

	ownerOpts := env.L2.TransactOpts("Owner")
	tx, err := arbRetryableTx.Keepalive(&ownerOpts, ticketID)
	env.Require(err, "Keepalive")
	env.L2.EnsureTxSucceeded(tx)
	timeoutAfter, err := arbRetryableTx.GetTimeout(callOpts, ticketID)
	env.Require(err, "GetTimeout after Keepalive")
	env.EqualBig(arbmath.BigAdd(timeoutBefore, big.NewInt(retryables.RetryableLifetimeSeconds)), timeoutAfter,
		"timeout after Keepalive")
}

func testRunKeepaliveAndRetryableExpiry(env *systest.Env) {
	setup(env)
	simpleAddr, _ := deploySimple(env, env.L2.TransactOpts("Owner"))
	ticketID := submitFailingRetryable(env, simpleAddr)
	arbRetryableTx, err := precompilesgen.NewArbRetryableTx(types.ArbRetryableTxAddress, env.L2.Client)
	env.Require(err)
	keepAlive(env, arbRetryableTx, ticketID)

	timestamp := warpTime(env, 0, retryables.RetryableLifetimeSeconds)
	_, err = arbRetryableTx.GetTimeout(&bind.CallOpts{Context: env.Ctx}, ticketID)
	env.Require(err, "GetTimeout one lifetime after Keepalive")

	warpTime(env, timestamp, retryables.RetryableLifetimeSeconds)
	requireNoTicket(env, arbRetryableTx, ticketID)
}

func testRunKeepaliveAndCancelRetryable(env *systest.Env) {
	setup(env)
	simpleAddr, _ := deploySimple(env, env.L2.TransactOpts("Owner"))
	ticketID := submitFailingRetryable(env, simpleAddr)
	arbRetryableTx, err := precompilesgen.NewArbRetryableTx(types.ArbRetryableTxAddress, env.L2.Client)
	env.Require(err)
	keepAlive(env, arbRetryableTx, ticketID)

	beneficiaryOpts := env.L2.TransactOpts("Beneficiary")
	tx, err := arbRetryableTx.Cancel(&beneficiaryOpts, ticketID)
	env.Require(err, "Cancel")
	env.L2.EnsureTxSucceeded(tx)
	requireNoTicket(env, arbRetryableTx, ticketID)
}

// testRunRetryableRedeemBlockGasUsage checks that a redeem given the whole
// block gas limit still leaves room for another transaction in its block.
func testRunRetryableRedeemBlockGasUsage(env *systest.Env) {
	setup(env)
	simpleAddr, _ := deploySimple(env, env.L2.TransactOpts("Owner"))
	ticketID := submitFailingRetryable(env, simpleAddr)

	arbRetryableTxABI, err := precompilesgen.ArbRetryableTxMetaData.GetAbi()
	env.Require(err)
	redeemData, err := arbRetryableTxABI.Pack("redeem", ticketID)
	env.Require(err)
	redeemTx := env.L2.Info.PrepareTxTo("Faucet", &types.ArbRetryableTxAddress, l2pricing.InitialPerBlockGasLimitV6, big.NewInt(0), redeemData)

	burnAmount := uint64(20 * 1e6)
	arbosTestABI, err := precompilesgen.ArbosTestMetaData.GetAbi()
	env.Require(err)
	burnData, err := arbosTestABI.Pack("burnArbGas", arbmath.UintToBig(burnAmount-env.L2.Info.TransferGas))
	env.Require(err)
	burnTx := env.L2.Info.PrepareTxTo("Faucet", &types.ArbosTestAddress, burnAmount, big.NewInt(0), burnData)

	receipts := env.SendSignedTxBatchViaL1(types.Transactions{redeemTx, burnTx})
	redeemReceipt, burnReceipt := receipts[0], receipts[1]
	env.Len(redeemReceipt.Logs, 1, "redeem logs")
	retryReceipt := waitForReceipt(env, redeemReceipt.Logs[0].Topics[2])
	env.Equal(types.ReceiptStatusSuccessful, retryReceipt.Status, "retry status")
	env.EqualBig(redeemReceipt.BlockNumber, burnReceipt.BlockNumber, "burn tx block against the redeem's")
}
