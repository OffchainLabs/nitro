// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"runtime"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/eth/gasestimator"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/arbos/retryables"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/node_interfacegen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

func init() {
	systest.Test(testRunDebugTraceCallForRecentBlock, systest.WithL1(), systest.WithoutChainOwner(),
		systest.WithNodeConfig(func(cfg *systest.NodeConfig, _ *systest.Env) { cfg.Exec.Caching.Archive = true }))
	// Exclusive, because every live tracer in the process records into liveTraced.
	systest.Test(testRunLiveTracingInNode, systest.WithoutChainOwner(), systest.WithExclusive(),
		systest.WithL1(), systest.WithoutExternalFollower(),
		systest.WithFollower(systest.Config(func(cfg *systest.NodeConfig, _ *systest.Env) { cfg.Exec.VmTrace.TracerName = liveTracerName })))
	systest.Test(testRunDebugAPI)
	systest.Test(testRunStorageRangeAtTxIndex)
	systest.Test(testRunStorageRangeAtRegeneratedState, systest.WithStateScheme(systest.StateSchemeHash),
		systest.WithNodeConfig(func(cfg *systest.NodeConfig, _ *systest.Env) {
			cfg.Exec.Caching.Archive = false
			cfg.Exec.Caching.BlockCount = 1
			cfg.Exec.Caching.BlockAge = 0
		}))
	systest.Test(testRunPrestateTracingSimple)
	systest.Test(testRunArbTxTypesTracingPrestateTracerAndCallTracer, systest.WithL1())
	// Below ArbOS 20 the brotli level is 0, which matches every zero-valued slot the check reads.
	systest.Test(testRunPrestateTracerRegistersArbitrumStorage, systest.WithPrestateTracerChecks(),
		systest.MinArbOS(params.ArbosVersion_20))
	systest.Test(testRunReproTraceTimeoutEmptyCallstackPanic)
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
	blocks map[uint64]struct{}
}

// LiveDirectory is an unsynchronized map, so the tracer registers before any node starts.
func init() {
	tracers.LiveDirectory.Register(liveTracerName, func(json.RawMessage) (*tracing.Hooks, error) {
		liveTraced.Lock()
		liveTraced.txs = make(map[common.Hash]struct{})
		liveTraced.blocks = make(map[uint64]struct{})
		liveTraced.Unlock()
		return &tracing.Hooks{
			OnTxStart: func(_ *tracing.VMContext, tx *types.Transaction, from common.Address) {
				if from == types.ArbosAddress {
					return
				}
				liveTraced.Lock()
				defer liveTraced.Unlock()
				liveTraced.txs[tx.Hash()] = struct{}{}
			},
			OnBlockStart: func(ev tracing.BlockEvent) {
				liveTraced.Lock()
				defer liveTraced.Unlock()
				liveTraced.blocks[ev.Block.NumberU64()] = struct{}{}
			},
		}, nil
	})
}

func testRunLiveTracingInNode(env *systest.Env) {
	env.L2.Info.GenerateAccount("User")
	const numTxs = 20
	sent := make(map[common.Hash]struct{}, numTxs)
	for range numTxs {
		tx, _ := env.L2.TransferBalance("Owner", "User", big.NewInt(1e18))
		sent[tx.Hash()] = struct{}{}
	}

	env.WaitForFollowersSync()
	totalBlocks, err := env.Follower().Client.BlockNumber(env.Ctx)
	env.Require(err)

	liveTraced.Lock()
	defer liveTraced.Unlock()
	env.Equal(sent, liveTraced.txs, "transactions seen by the live tracer")
	// The delayed sequencer can start another block after the head is read.
	var traced uint64
	for number := range liveTraced.blocks {
		if number <= totalBlocks {
			traced++
		}
	}
	env.Equal(totalBlocks, traced, "blocks up to the follower's head seen by the live tracer")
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
	receipt := env.L2.Succeeds(tx, err)
	env.Len(testhelpers.LogsFrom(receipt.Logs, types.ArbSysAddress), 1, "SendTxToL1 logs")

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

	var firstPage eth.StorageRangeResult
	env.Require(l2rpc.CallContext(env.Ctx, &firstPage, "debug_storageRangeAt", receipt.BlockHash, 0, types.ArbosStateAddress, hexutil.Bytes{}, 2))
	env.Len(firstPage.Storage, 2, "debug_storageRangeAt first page")
	env.NotNil(firstPage.NextKey, "debug_storageRangeAt next key")
	var secondPage eth.StorageRangeResult
	env.Require(l2rpc.CallContext(env.Ctx, &secondPage, "debug_storageRangeAt", receipt.BlockHash, 0, types.ArbosStateAddress, hexutil.Bytes(firstPage.NextKey.Bytes()), 1))
	env.Len(secondPage.Storage, 1, "debug_storageRangeAt second page")
	_, ok := secondPage.Storage[*firstPage.NextKey]
	env.True(ok, "debug_storageRangeAt second page %+v does not start at next key %v", secondPage.Storage, firstPage.NextKey)
}

func testRunStorageRangeAtTxIndex(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	simpleAddress, tx, simple, err := localgen.DeploySimple(&auth, env.L2.Client)
	env.L2.Succeeds(tx, err)
	tx, err = simple.Increment(&auth)
	env.L2.Succeeds(tx, err)

	nonce, err := env.L2.Client.PendingNonceAt(env.Ctx, auth.From)
	env.Require(err)
	auth.NoSend = true
	var increments []*types.Transaction
	for i := range uint64(2) {
		auth.Nonce = new(big.Int).SetUint64(nonce + i)
		increment, err := simple.Increment(&auth)
		env.Require(err)
		increments = append(increments, increment)
	}
	block, errs := env.L2.SequenceInOneBlock(increments...)
	for i, err := range errs {
		env.Require(err, "sequencing increment %d", i)
	}
	env.L2.Succeeds(increments[0], nil)
	second := env.L2.Succeeds(increments[1], nil)

	storageAt := func(blockNrOrHash rpc.BlockNumberOrHash, txIndex int) eth.StorageRangeResult {
		var result eth.StorageRangeResult
		env.Require(env.L2.Client.Client().CallContext(env.Ctx, &result, "debug_storageRangeAt", blockNrOrHash, txIndex, simpleAddress, hexutil.Bytes{}, 1000))
		return result
	}
	blockHash := rpc.BlockNumberOrHashWithHash(block.Hash(), false)
	counterKey := crypto.Keccak256Hash(common.Hash{}.Bytes())
	for txIndex := range int(second.TransactionIndex) + 1 {
		env.Equal(common.BigToHash(common.Big1), storageAt(blockHash, txIndex).Storage[counterKey].Value, "counter at tx index %d", txIndex)
	}
	pending := storageAt(rpc.BlockNumberOrHashWithNumber(rpc.PendingBlockNumber), 0)
	env.Equal(common.BigToHash(common.Big1), pending.Storage[counterKey].Value, "counter at the pending block")
}

func testRunStorageRangeAtRegeneratedState(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	simpleAddress, tx, simple, err := localgen.DeploySimple(&auth, env.L2.Client)
	env.L2.Succeeds(tx, err)
	tx, err = simple.Increment(&auth)
	env.L2.Succeeds(tx, err)
	tx, err = simple.Increment(&auth)
	target := env.L2.Succeeds(tx, err)
	for range 8 {
		tx, err = simple.Increment(&auth)
		env.L2.Succeeds(tx, err)
	}

	bc := env.L2.Internals().Exec.Backend.ArbInterface().BlockChain()
	parent := bc.GetHeaderByNumber(target.BlockNumber.Uint64() - 1)
	env.NotNil(parent, "parent of block %v", target.BlockNumber)
	env.WaitFor("parent state to be pruned", func() bool {
		runtime.GC()
		_, err = bc.StateAt(parent.Root, parent.Number, parent.Time)
		return err != nil
	})
	missingNode := &trie.MissingNodeError{}
	env.True(errors.As(err, &missingNode), "StateAt failed with unexpected error: %v", err)

	var result eth.StorageRangeResult
	env.Require(env.L2.Client.Client().CallContext(env.Ctx, &result, "debug_storageRangeAt", target.BlockHash, 0, simpleAddress, hexutil.Bytes{}, 1))
	counterKey := crypto.Keccak256Hash(common.Hash{}.Bytes())
	env.Equal(common.BigToHash(common.Big1), result.Storage[counterKey].Value, "counter before the second increment")
}

func testRunPrestateTracingSimple(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	sender := env.L2.Info.GetAddress("Owner")
	receiver := env.L2.Info.GetAddress("User2")
	ownerOldBalance := env.L2.BalanceAt(sender)

	value := big.NewInt(1e6)
	tx, receipt := env.L2.TransferBalance("Owner", "User2", value)

	result := tracePrestateDiff(env, tx.Hash())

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

	// Test prestate tracing of a ArbitrumDepositTx type tx
	faucetAddr := env.L1.Info.GetAddress("Faucet")
	oldBalance := env.L2.BalanceAt(faucetAddr)
	txOpts := env.L1.TransactOpts("Faucet")
	txOpts.Value = big.NewInt(13)
	// Mined before the retryable is sent, because LookupL2Tx expects one submission per L1 block.
	depositReceipt := env.L1.Succeeds(delayedInbox.DepositEth439370b1(&txOpts))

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
	retryableReceipt := env.L1.Succeeds(delayedInbox.CreateRetryableTicket(&usertxoptsL1, user2Address, callValue, big.NewInt(1e16),
		beneficiaryAddress, beneficiaryAddress, arbmath.UintToBig(estimate), big.NewInt(l2pricing.InitialBaseFeeWei*2), callData))
	env.L1.WaitForDelayBlocks()

	l2Tx := env.LookupL2Tx(depositReceipt)
	l2Receipt := env.L2.Succeeds(l2Tx, nil)
	newBalance := env.L2.BalanceAtBlock(faucetAddr, l2Receipt.BlockNumber)
	env.EqualBig(txOpts.Value, arbmath.BigSub(newBalance, oldBalance), "deposited amount")

	result := tracePrestateDiff(env, l2Tx.Hash())
	_, ok := result.Pre[faucetAddr]
	env.True(ok, "Faucet account not found in the result of prestate tracer")
	// Nonce shouldn't exist in the Post map of the trace in DiffMode
	env.True(!l2Tx.SkipNonceChecks() || result.Post[faucetAddr].Nonce == nil, "Faucet account's nonce should remain unchanged")
	env.EqualBig(oldBalance, result.Pre[faucetAddr].Balance.ToInt(), "initial balance of Faucet")
	env.EqualBig(arbmath.BigAdd(oldBalance, txOpts.Value), result.Post[faucetAddr].Balance.ToInt(), "final balance of Faucet")
	traceBlockWithCallTracer(env, l2Receipt.BlockNumber)

	l2Tx = env.LookupL2Tx(retryableReceipt)
	receipt := env.L2.Succeeds(l2Tx, nil)
	env.EqualBig(callValue, env.L2.BalanceAt(user2Address), "User2 balance")
	ticketID := receipt.Logs[0].Topics[1]
	firstRetryTxID := receipt.Logs[1].Topics[2]

	// Trace ArbitrumSubmitRetryableTx
	result = tracePrestateDiff(env, l2Tx.Hash())
	escrowAddr := retryables.RetryableEscrowAddress(ticketID)
	_, ok = result.Pre[escrowAddr]
	env.True(!ok, "Escrow account found in the result of prestate tracer for a ArbitrumSubmitRetryableTx transaction, its initial balance is zero so it shouldn't have been")
	env.EqualBig(callValue, result.Post[escrowAddr].Balance.ToInt(), "final balance of Escrow")
	traceBlockWithCallTracer(env, receipt.BlockNumber)

	// Trace ArbitrumRetryTx
	result = tracePrestateDiff(env, firstRetryTxID)
	_, ok = result.Pre[user2Address]
	env.True(!ok, "User2 account found in the result of prestate tracer, its initial balance is zero so it shouldn't have been")
	env.EqualBig(callValue, result.Post[user2Address].Balance.ToInt(), "final balance of User2")
}

func tracePrestateDiff(env *systest.Env, txHash common.Hash) arbtest.PrestateTrace {
	result, err := arbtest.TracePrestateDiff(env.Ctx, env.L2.Client.Client(), txHash)
	env.Require(err)
	return result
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
	env.L2.Succeeds(tx, err)

	statedb, err := env.L2.Internals().Exec.Backend.ArbInterface().BlockChain().State()
	env.Require(err)
	arbosSt, err := arbosState.OpenArbosState(statedb, burn.NewSystemBurner(nil, false))
	env.Require(err)

	var result map[common.Address]*arbtest.PrestateAccount
	env.Require(env.L2.Client.Client().CallContext(env.Ctx, &result, "debug_traceTransaction", tx.Hash(), map[string]any{"tracer": "prestateTracer"}))

	// ArbOSVersion and BrotliCompressionLevel storage slots should be accessed by arbos so we check if the current values of these appear in the prestateTrace
	arbOSVersionHash := common.BigToHash(new(big.Int).SetUint64(arbosSt.ArbOSVersion()))
	bcl, err := arbosSt.BrotliCompressionLevel()
	env.Require(err)
	bclHash := common.BigToHash(new(big.Int).SetUint64(bcl))

	arbosStorage, ok := result[types.ArbosStateAddress]
	env.True(ok, "ArbosStateAddress storage accesses not logged in the prestateTracer's trace")
	var foundVersion, foundBCL bool
	for _, val := range arbosStorage.Storage {
		foundVersion = foundVersion || val == arbOSVersionHash
		foundBCL = foundBCL || val == bclHash
	}
	env.True(foundVersion, "ArbOSVersion storage access not logged in the prestateTracer's trace")
	env.True(foundBCL, "BrotliCompressionLevel storage access not logged in the prestateTracer's trace")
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
