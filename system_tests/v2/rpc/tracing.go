// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package rpc

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/eth/gasestimator"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/arbos/retryables"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/node_interfacegen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
)

var tracingTests = []systest.Scenario{
	systest.Test(testRunDebugTraceCallForRecentBlock, systest.WithL1(), systest.WithoutChainOwner(),
		systest.WithExecConfigOverride(func(cfg *gethexec.Config) { cfg.Caching.Archive = true })),
	// One cell under CI's state-scheme matrix, because every live tracer in the process records into liveTraced.
	systest.Test(testRunLiveTracingInNode, systest.WithMultiNode(), systest.WithoutChainOwner(),
		systest.WithStateScheme(systest.StateSchemeHash),
		systest.WithFollowerExecConfigOverride(func(cfg *gethexec.Config) { cfg.VmTrace.TracerName = liveTracerName })),
	systest.Test(testRunDebugAPI),
	systest.Test(testRunPrestateTracingSimple),
	systest.Test(testRunArbTxTypesTracingPrestateTracerAndCallTracer, systest.WithL1()),
	// Below ArbOS 20 the brotli level is 0, which matches every zero-valued slot the check reads.
	systest.Test(testRunPrestateTracerRegistersArbitrumStorage, systest.WithPrestateTracerChecks(),
		systest.MinArbOS(params.ArbosVersion_20)),
	systest.Test(testRunReproTraceTimeoutEmptyCallstackPanic),
}

var prestateDiffConfig = map[string]any{
	"tracer":       "prestateTracer",
	"tracerConfig": map[string]any{"diffMode": true},
}

func testRunDebugTraceCallForRecentBlock(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	env.L2.Info.GenerateAccount("User3")
	sometx := env.L2.Info.PrepareTx("User2", "User3", env.L2.Info.TransferGas, common.Big1, nil)
	txArgs := map[string]any{
		"from":         env.L2.Info.GetAddress("User2"),
		"to":           sometx.To(),
		"gas":          hexutil.Uint64(sometx.Gas()),
		"maxFeePerGas": (*hexutil.Big)(sometx.GasFeeCap()),
		"value":        (*hexutil.Big)(sometx.Value()),
		"nonce":        hexutil.Uint64(sometx.Nonce()),
		"data":         hexutil.Bytes(sometx.Data()),
	}
	l2rpc := env.L2.Client.Client()
	probeRecentBlocks(env, func(ctx context.Context, blockHash common.Hash) (bool, error) {
		var res json.RawMessage
		err := l2rpc.CallContext(ctx, &res, "debug_traceCall", txArgs, blockHash, nil)
		if err == nil {
			return true, nil
		}
		if (strings.Contains(err.Error(), "not currently canonical") || strings.Contains(err.Error(), "not found")) &&
			!strings.Contains(err.Error(), "missing trie node") {
			return false, nil
		}
		return false, err
	})
}

const liveTracerName = "systestLiveTracer"

var liveTraced struct {
	sync.Mutex
	txs    map[common.Hash]struct{}
	blocks uint64
}

// LiveDirectory is an unsynchronized map, so the tracer registers before any node starts.
func init() {
	liveTraced.txs = make(map[common.Hash]struct{})
	tracers.LiveDirectory.Register(liveTracerName, func(json.RawMessage) (*tracing.Hooks, error) {
		return &tracing.Hooks{
			OnTxStart: func(_ *tracing.VMContext, tx *types.Transaction, from common.Address) {
				if from == types.ArbosAddress {
					return
				}
				liveTraced.Lock()
				defer liveTraced.Unlock()
				liveTraced.txs[tx.Hash()] = struct{}{}
			},
			OnBlockStart: func(tracing.BlockEvent) {
				liveTraced.Lock()
				defer liveTraced.Unlock()
				liveTraced.blocks++
			},
		}, nil
	})
}

func testRunLiveTracingInNode(env *systest.Env) {
	liveTraced.Lock()
	liveTraced.txs = make(map[common.Hash]struct{})
	liveTraced.blocks = 0
	liveTraced.Unlock()

	env.L2.Info.GenerateAccount("User")
	recipient := util.RemapL1Address(env.L2.Info.GetAddress("User"))
	const numTxs = 20
	sent := make(map[common.Hash]struct{}, numTxs)
	for range numTxs {
		tx := env.L2.Info.PrepareTxTo("Owner", &recipient, env.L2.Info.TransferGas, big.NewInt(1e18), nil)
		env.L2.SendTx(tx)
		env.L2.EnsureTxSucceeded(tx)
		sent[tx.Hash()] = struct{}{}
	}

	env.WaitForFollowersSync()
	totalBlocks, err := env.Follower().Client.BlockNumber(env.Ctx)
	env.Require(err)

	liveTraced.Lock()
	defer liveTraced.Unlock()
	env.Equal(sent, liveTraced.txs, "transactions seen by the live tracer")
	env.Equal(totalBlocks, liveTraced.blocks, "blocks seen by the live tracer")
}

func testRunDebugAPI(env *systest.Env) {
	l2rpc := env.L2.Client.Client()

	var dump state.Dump
	env.Require(l2rpc.CallContext(env.Ctx, &dump, "debug_dumpBlock", rpc.LatestBlockNumber))
	env.Require(l2rpc.CallContext(env.Ctx, &dump, "debug_dumpBlock", rpc.PendingBlockNumber))

	var badBlocks []eth.BadBlockArgs
	env.Require(l2rpc.CallContext(env.Ctx, &badBlocks, "debug_getBadBlocks"))

	var dumpIt state.Dump
	env.Require(l2rpc.CallContext(env.Ctx, &dumpIt, "debug_accountRange", rpc.LatestBlockNumber, hexutil.Bytes{}, 10, true, true, false))
	env.Require(l2rpc.CallContext(env.Ctx, &dumpIt, "debug_accountRange", rpc.PendingBlockNumber, hexutil.Bytes{}, 10, true, true, false))

	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	withdrawalValue := big.NewInt(1000000000)
	auth.Value = withdrawalValue
	tx, err := arbSys.SendTxToL1(&auth, common.Address{}, []byte{})
	env.Require(err)
	receipt := env.L2.EnsureTxSucceeded(tx)
	env.Len(receipt.Logs, 1, "SendTxToL1 logs")

	js := `{
		"onBalanceChange": function(balanceChange) {
			if (!this.balanceChanges) {
				this.balanceChanges = [];
			}
			this.balanceChanges.push({
				addr: balanceChange.addr,
				prev: balanceChange.prev,
				new: balanceChange.new,
				reason: balanceChange.reason
			});
		},
		"result": function() { return this.balanceChanges || []; },
		"fault":  function() { return this.names; },
		names: []
	}`
	type balanceChangeJS struct {
		Addr   common.Address `json:"addr"`
		Prev   big.Int        `json:"prev"`
		New    big.Int        `json:"new"`
		Reason string         `json:"reason"`
	}
	var jsTrace []balanceChangeJS
	env.Require(l2rpc.CallContext(env.Ctx, &jsTrace, "debug_traceTransaction", tx.Hash(), &tracers.TraceConfig{Tracer: &js}))
	found := false
	for _, balChange := range jsTrace {
		if balChange.Reason == tracing.BalanceDecreaseWithdrawToL1.Str() &&
			balChange.Addr == types.ArbSysAddress &&
			balChange.Prev.Cmp(withdrawalValue) == 0 &&
			balChange.New.Cmp(common.Big0) == 0 {
			found = true
		}
	}
	env.True(found, "balanceChanges in tracing via js tracer didn't register withdrawal of funds to L1: %+v", jsTrace)
}

func testRunPrestateTracingSimple(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	sender := env.L2.Info.GetAddress("Owner")
	receiver := env.L2.Info.GetAddress("User2")
	ownerOldBalance := env.L2.BalanceAt(sender)

	value := big.NewInt(1e6)
	tx, receipt := env.L2.TransferBalance("Owner", "User2", value)

	var result arbtest.PrestateTrace
	env.Require(env.L2.Client.Client().CallContext(env.Ctx, &result, "debug_traceTransaction", tx.Hash(), prestateDiffConfig))

	env.EqualBig(ownerOldBalance, result.Pre[sender].Balance.ToInt(), "initial balance of sender")
	_, ok := result.Pre[receiver]
	env.True(!ok, "receiver account found in the result of prestate tracer, its initial balance is zero so it shouldn't have been")
	expBalance := arbmath.BigSub(ownerOldBalance, value)
	expBalance = arbmath.BigSub(expBalance, arbmath.BigMulByUint(receipt.EffectiveGasPrice, receipt.GasUsed))
	env.EqualBig(expBalance, result.Post[sender].Balance.ToInt(), "final balance of sender")
	env.EqualBig(env.L2.BalanceAtBlock(sender, receipt.BlockNumber), result.Post[sender].Balance.ToInt(), "final balance of sender against the chain")
	env.EqualBig(value, result.Post[receiver].Balance.ToInt(), "final balance of receiver")
	env.Equal(*result.Pre[sender].Nonce+1, *result.Post[sender].Nonce, "sender nonce increment")
}

func testRunArbTxTypesTracingPrestateTracerAndCallTracer(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	env.L2.Info.GenerateAccount("Beneficiary")
	env.L2.Info.GenerateAccount("Burn")
	// A deposit could otherwise push the L2 Faucet's balance past a uint256.
	env.L2.TransferBalance("Faucet", "Burn", arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12)))
	delayedInbox := env.L1.DelayedInbox()
	l2rpc := env.L2.Client.Client()

	// Test prestate tracing of a ArbitrumDepositTx type tx
	faucetAddr := env.L1.Info.GetAddress("Faucet")
	oldBalance := env.L2.BalanceAt(faucetAddr)
	txOpts := env.L1.TransactOpts("Faucet")
	txOpts.Value = big.NewInt(13)
	l1tx, err := delayedInbox.DepositEth439370b1(&txOpts)
	env.Require(err)
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)
	env.L1.WaitForDelayBlocks()

	l2Tx := env.LookupL2Tx(l1Receipt)
	l2Receipt := env.L2.EnsureTxSucceeded(l2Tx)
	newBalance := env.L2.BalanceAtBlock(faucetAddr, l2Receipt.BlockNumber)
	env.EqualBig(txOpts.Value, arbmath.BigSub(newBalance, oldBalance), "deposited amount")

	var result arbtest.PrestateTrace
	env.Require(l2rpc.CallContext(env.Ctx, &result, "debug_traceTransaction", l2Tx.Hash(), prestateDiffConfig))
	_, ok := result.Pre[faucetAddr]
	env.True(ok, "Faucet account not found in the result of prestate tracer")
	// Nonce shouldn't exist in the Post map of the trace in DiffMode
	env.True(!l2Tx.SkipNonceChecks() || result.Post[faucetAddr].Nonce == nil, "Faucet account's nonce should remain unchanged")
	env.EqualBig(oldBalance, result.Pre[faucetAddr].Balance.ToInt(), "initial balance of Faucet")
	env.EqualBig(arbmath.BigAdd(oldBalance, txOpts.Value), result.Post[faucetAddr].Balance.ToInt(), "final balance of Faucet")
	traceBlockWithCallTracer(env, l2Receipt.BlockNumber)

	// Test prestate tracing of a ArbitrumSubmitRetryableTx type tx
	user2Address := env.L2.Info.GetAddress("User2")
	beneficiaryAddress := env.L2.Info.GetAddress("Beneficiary")
	deposit := arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12))
	callValue := big.NewInt(1e6)
	callData := []byte{0x32, 0x42, 0x32, 0x88} // increase the cost to beyond that of params.TxGas

	nodeInterface, err := node_interfacegen.NewNodeInterface(types.NodeInterfaceAddress, env.L2.Client)
	env.Require(err)
	usertxoptsL2 := env.L2.TransactOpts("Faucet")
	usertxoptsL2.NoSend = true
	usertxoptsL2.GasMargin = 0
	tx, err := nodeInterface.EstimateRetryableTicket(&usertxoptsL2, usertxoptsL2.From, deposit, user2Address, callValue,
		beneficiaryAddress, beneficiaryAddress, callData)
	env.Require(err, "failed to estimate retryable submission")
	estimate := tx.Gas()
	expectedEstimate := params.TxGas + params.TxDataNonZeroGasEIP2028*4
	env.True(float64(estimate) <= float64(expectedEstimate)*(1+gasestimator.EstimateGasErrorRatio),
		"estimated retryable ticket at %v gas but expected %v, with error margin of %v", estimate, expectedEstimate, gasestimator.EstimateGasErrorRatio)

	usertxoptsL1 := env.L1.TransactOpts("Faucet")
	usertxoptsL1.Value = deposit
	l1tx, err = delayedInbox.CreateRetryableTicket(&usertxoptsL1, user2Address, callValue, big.NewInt(1e16),
		beneficiaryAddress, beneficiaryAddress, arbmath.UintToBig(estimate), big.NewInt(l2pricing.InitialBaseFeeWei*2), callData)
	env.Require(err)
	l1Receipt = env.L1.EnsureTxSucceeded(l1tx)
	env.L1.WaitForDelayBlocks()

	l2Tx = env.LookupL2Tx(l1Receipt)
	receipt := env.L2.EnsureTxSucceeded(l2Tx)
	env.EqualBig(callValue, env.L2.BalanceAt(user2Address), "User2 balance")
	ticketID := receipt.Logs[0].Topics[1]
	firstRetryTxID := receipt.Logs[1].Topics[2]

	// Trace ArbitrumSubmitRetryableTx
	result = arbtest.PrestateTrace{}
	env.Require(l2rpc.CallContext(env.Ctx, &result, "debug_traceTransaction", l2Tx.Hash(), prestateDiffConfig))
	escrowAddr := retryables.RetryableEscrowAddress(ticketID)
	_, ok = result.Pre[escrowAddr]
	env.True(!ok, "Escrow account found in the result of prestate tracer for a ArbitrumSubmitRetryableTx transaction, its initial balance is zero so it shouldn't have been")
	env.EqualBig(callValue, result.Post[escrowAddr].Balance.ToInt(), "final balance of Escrow")
	traceBlockWithCallTracer(env, receipt.BlockNumber)

	// Trace ArbitrumRetryTx
	result = arbtest.PrestateTrace{}
	env.Require(l2rpc.CallContext(env.Ctx, &result, "debug_traceTransaction", firstRetryTxID, prestateDiffConfig))
	_, ok = result.Pre[user2Address]
	env.True(!ok, "User2 account found in the result of prestate tracer, its initial balance is zero so it shouldn't have been")
	env.EqualBig(callValue, result.Post[user2Address].Balance.ToInt(), "final balance of User2")
}

func traceBlockWithCallTracer(env *systest.Env, number *big.Int) {
	for _, onlyTopCall := range []bool{false, true} {
		var blockTrace json.RawMessage
		config := map[string]any{"tracer": "callTracer", "tracerConfig": map[string]any{"onlyTopCall": onlyTopCall}}
		env.Require(env.L2.Client.Client().CallContext(env.Ctx, &blockTrace, "debug_traceBlockByNumber", rpc.BlockNumber(number.Int64()), config),
			"callTracer onlyTopCall=%v on block %d", onlyTopCall, number)
	}
}

func testRunPrestateTracerRegistersArbitrumStorage(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err, "could not bind ArbOwner contract")

	// Schedule a noop upgrade
	tx, err := arbOwner.ScheduleArbOSUpgrade(&auth, 1, 1)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	statedb, err := env.L2.ExecNode.Backend.ArbInterface().BlockChain().State()
	env.Require(err)
	arbosSt, err := arbosState.OpenArbosState(statedb, burn.NewSystemBurner(nil, false))
	env.Require(err)

	var result map[common.Address]*arbtest.PrestateAccount
	prestateTracer := "prestateTracer"
	env.Require(env.L2.Client.Client().CallContext(env.Ctx, &result, "debug_traceTransaction", tx.Hash(), &tracers.TraceConfig{Tracer: &prestateTracer}))

	// ArbOSVersion and BrotliCompressionLevel storage slots should be accessed by arbos so we check if the current values of these appear in the prestateTrace
	arbOSVersionHash := common.BigToHash(new(big.Int).SetUint64(arbosSt.ArbOSVersion()))
	bcl, err := arbosSt.BrotliCompressionLevel()
	env.Require(err)
	bclHash := common.BigToHash(new(big.Int).SetUint64(bcl))

	arbosStorage, ok := result[types.ArbosStateAddress]
	env.True(ok, "ArbosStateAddress storage accesses not logged in the prestateTracer's trace")
	found := 0
	for _, val := range arbosStorage.Storage {
		if val == arbOSVersionHash || val == bclHash {
			found++
		}
	}
	env.Equal(2, found, "ArbosStateAddress storage accesses for ArbOSVersion and BrotliCompressionLevel logged in the prestateTracer's trace")
}

// testRunReproTraceTimeoutEmptyCallstackPanic ensures a trace that times out before its
// top-level frame is captured returns an error instead of panicking the RPC handler. A
// 1ns timeout makes the interrupt win the race against OnEnter on otherwise normal txs.
func testRunReproTraceTimeoutEmptyCallstackPanic(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	var lastBlock uint64
	for range 5 {
		_, receipt := env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
		lastBlock = receipt.BlockNumber.Uint64()
	}

	l2rpc := env.L2.Client.Client()
	for _, tracer := range []string{"callTracer", "flatCallTracer", "erc7562Tracer"} {
		for range 50 {
			for bn := uint64(1); bn <= lastBlock; bn++ {
				var blockTrace json.RawMessage
				err := l2rpc.CallContext(env.Ctx, &blockTrace, "debug_traceBlockByNumber",
					rpc.BlockNumber(bn), // #nosec G115
					map[string]any{"tracer": tracer, "timeout": "1ns"})
				// A timed-out trace must either complete (nil) or report the timeout. It must
				// never crash the handler ("method handler crashed") or return the misleading
				// "incorrect number of top-level calls" when no top-level frame was captured.
				env.True(err == nil || strings.Contains(err.Error(), "execution timeout"),
					"tracer %s: timed-out trace returned unexpected error (want nil or \"execution timeout\"): %v", tracer, err)
			}
		}
	}
}
