// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbnode/db/read"
	"github.com/offchainlabs/nitro/arbnode/db/schema"
	"github.com/offchainlabs/nitro/arbnode/parent"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/node_interfacegen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

// ipcPath sits under os.TempDir, because a socket under a node's own data
// directory can pass macOS's 104-byte limit on socket paths.
var ipcPath = filepath.Join(os.TempDir(), fmt.Sprintf("systest-ipc-%d.ipc", os.Getpid()))

// hungListener queues connections and never answers them, so a classic
// redirect to it fails on ClassicRedirectTimeout rather than on a refusal.
var hungListener = sync.OnceValues(testhelpers.FreeTCPPortListener)

var apiTests = []systest.Scenario{
	systest.Test(testRunClassicRedirectURLNotLeaked, systest.WithStateScheme(systest.StateSchemeHash),
		systest.WithExecConfigOverride(func(cfg *gethexec.Config) {
			listener, err := hungListener()
			if err != nil {
				panic(fmt.Sprintf("classic redirect listener: %v", err))
			}
			cfg.RPC.ClassicRedirect = "http://" + listener.Addr().String()
			cfg.RPC.ClassicRedirectTimeout = 100 * time.Millisecond
		})),
	systest.Test(testRunEthConfig, systest.MatrixArbOS(params.ArbosVersion_59, params.ArbosVersion_70)),
	systest.Test(testRunEthSyncing,
		systest.WithMultiNode(systest.FollowerExecConfig(func(cfg *gethexec.Config, _ *systest.Env) {
			cfg.SyncMonitor.MsgLag = arbnode.TestSyncMonitorConfig.MsgLag
		}))),
	systest.Test(testRunLogSubscription, systest.WithPrestateTracerChecks()),
	// Exclusive, because every cell in the process would listen on ipcPath.
	systest.Test(testRunIpcRpc, systest.WithExclusive(),
		systest.WithStackConfigOverride(func(cfg *node.Config) { cfg.IPCPath = ipcPath })),
	systest.Test(testRunGetL1ConfirmationsForL2, systest.WithL1()),
	systest.Test(testRunParentChainEthConfigPolling, systest.WithL1()),
	systest.Test(testRunTimeboostedFieldInReceiptsObject,
		systest.WithNodeConfigOverride(func(cfg *arbnode.Config) { cfg.TransactionStreamer.TrackBlockMetadataFrom = 1 }),
		systest.WithExecConfigOverride(func(cfg *gethexec.Config) { cfg.BlockMetadataApiCacheSize = 0 })),
}

func testRunClassicRedirectURLNotLeaked(env *systest.Env) {
	var result json.RawMessage
	err := env.L2.Client.Client().CallContext(env.Ctx, &result, "arbtrace_call", map[string]any{}, []string{"trace"}, rpc.BlockNumberOrHashWithNumber(0))
	env.NotNil(err, "arbtrace_call succeeded against an unreachable classic redirect")
	env.Equal("Failed to call fallback API", err.Error())
}

func testRunEthConfig(env *systest.Env) {
	var result json.RawMessage
	env.Require(env.L2.Client.Client().CallContext(env.Ctx, &result, "eth_config"))

	// Types are duplicated from go-ethereum/internal/ethapi/api.go
	type config struct {
		ActivationTime  uint64                    `json:"activationTime"`
		BlobSchedule    *params.BlobConfig        `json:"blobSchedule"`
		ChainId         *hexutil.Big              `json:"chainId"`
		ForkId          hexutil.Bytes             `json:"forkId"`
		Precompiles     map[string]common.Address `json:"precompiles"`
		SystemContracts map[string]common.Address `json:"systemContracts"`
	}
	type configResponse struct {
		Current *config `json:"current"`
		Next    *config `json:"next"`
		Last    *config `json:"last"`
	}
	// The fork id hashes the genesis block, which the initial ArbOS version shapes.
	arbosVersion := env.Spec.ArbOSVersion.Unwrap()
	forkIds := map[uint64]string{
		params.ArbosVersion_59: "0x01be853f",
		params.ArbosVersion_70: "0xba6d4b76",
	}
	forkId, ok := forkIds[arbosVersion]
	env.True(ok, "no expected fork id for ArbOS %d", arbosVersion)
	want := &configResponse{
		Current: &config{
			ActivationTime: 0,
			BlobSchedule:   nil,
			ChainId:        (*hexutil.Big)(hexutil.MustDecodeBig("0x64aba")),
			ForkId:         (hexutil.Bytes)(hexutil.MustDecode(forkId)),
			Precompiles: map[string]common.Address{
				"ArbAddressTable":       common.HexToAddress("0x0000000000000000000000000000000000000066"),
				"ArbAggregator":         common.HexToAddress("0x000000000000000000000000000000000000006d"),
				"ArbBLS":                common.HexToAddress("0x0000000000000000000000000000000000000067"),
				"ArbDebug":              common.HexToAddress("0x00000000000000000000000000000000000000ff"),
				"ArbFunctionTable":      common.HexToAddress("0x0000000000000000000000000000000000000068"),
				"ArbGasInfo":            common.HexToAddress("0x000000000000000000000000000000000000006c"),
				"ArbInfo":               common.HexToAddress("0x0000000000000000000000000000000000000065"),
				"ArbNativeTokenManager": common.HexToAddress("0x0000000000000000000000000000000000000073"),
				"ArbOwner":              common.HexToAddress("0x0000000000000000000000000000000000000070"),
				"ArbOwnerPublic":        common.HexToAddress("0x000000000000000000000000000000000000006b"),
				"ArbRetryableTx":        common.HexToAddress("0x000000000000000000000000000000000000006e"),
				"ArbStatistics":         common.HexToAddress("0x000000000000000000000000000000000000006f"),
				"ArbSys":                common.HexToAddress("0x0000000000000000000000000000000000000064"),
				"ArbWasm":               common.HexToAddress("0x0000000000000000000000000000000000000071"),
				"ArbWasmCache":          common.HexToAddress("0x0000000000000000000000000000000000000072"),
				"ArbosActs":             common.HexToAddress("0x00000000000000000000000000000000000a4b05"),
				"ArbosTest":             common.HexToAddress("0x0000000000000000000000000000000000000069"),
				"BLAKE2F":               common.HexToAddress("0x0000000000000000000000000000000000000009"),
				"BLS12_G1ADD":           common.HexToAddress("0x000000000000000000000000000000000000000b"),
				"BLS12_G1MSM":           common.HexToAddress("0x000000000000000000000000000000000000000c"),
				"BLS12_G2ADD":           common.HexToAddress("0x000000000000000000000000000000000000000d"),
				"BLS12_G2MSM":           common.HexToAddress("0x000000000000000000000000000000000000000e"),
				"BLS12_MAP_FP2_TO_G2":   common.HexToAddress("0x0000000000000000000000000000000000000011"),
				"BLS12_MAP_FP_TO_G1":    common.HexToAddress("0x0000000000000000000000000000000000000010"),
				"BLS12_PAIRING_CHECK":   common.HexToAddress("0x000000000000000000000000000000000000000f"),
				"BN254_ADD":             common.HexToAddress("0x0000000000000000000000000000000000000006"),
				"BN254_MUL":             common.HexToAddress("0x0000000000000000000000000000000000000007"),
				"BN254_PAIRING":         common.HexToAddress("0x0000000000000000000000000000000000000008"),
				"ECREC":                 common.HexToAddress("0x0000000000000000000000000000000000000001"),
				"ID":                    common.HexToAddress("0x0000000000000000000000000000000000000004"),
				"KZG_POINT_EVALUATION":  common.HexToAddress("0x000000000000000000000000000000000000000a"),
				"MODEXP":                common.HexToAddress("0x0000000000000000000000000000000000000005"),
				"P256VERIFY":            common.HexToAddress("0x0000000000000000000000000000000000000100"),
				"RIPEMD160":             common.HexToAddress("0x0000000000000000000000000000000000000003"),
				"SHA256":                common.HexToAddress("0x0000000000000000000000000000000000000002"),
			},
			SystemContracts: map[string]common.Address{
				"HISTORY_STORAGE_ADDRESS": common.HexToAddress("0x0000f90827f1c53a10cb7a02335b175320002935"),
			},
		},
	}
	if arbosVersion >= params.ArbosVersion_TransactionFiltering {
		want.Current.Precompiles["ArbFilteredTransactionsManager"] = common.HexToAddress("0x0000000000000000000000000000000000000074")
	}
	got := &configResponse{}
	env.Require(json.Unmarshal(result, got))
	diff := cmp.Diff(want, got, cmp.Transformer("hex", func(in *hexutil.Big) string { return in.String() }))
	env.True(diff == "", "config mismatch (-want +got):\n%s", diff)
}

func testRunEthSyncing(env *systest.Env) {
	follower := env.Follower()
	streamer := follower.Consensus.TxStreamer
	// Stopped so the follower stores the new messages without executing them.
	streamer.StopAndWait()
	countBefore, err := streamer.GetMessageCount()
	env.Require(err)

	env.L2.Info.GenerateAccount("User2")
	const numTxs = 5
	for range numTxs {
		env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	}
	env.WaitForL1State("follower to store the new messages", func() bool {
		count, err := streamer.GetMessageCount()
		env.Require(err)
		return count >= countBefore+arbutil.MessageIndex(numTxs)
	})

	progress, err := follower.Client.SyncProgress(env.Ctx)
	env.Require(err)
	env.NotNil(progress, "eth_syncing returned nil while messages were unexecuted")
	for streamer.ExecuteNextMsg(env.Ctx) {
	}
	env.WaitFor("eth_syncing to return nil", func() bool {
		progress, err := follower.Client.SyncProgress(env.Ctx)
		env.Require(err)
		return progress == nil
	})
}

func testRunLogSubscription(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, env.L2.Client)
	env.Require(err)

	logChan := make(chan types.Log, 128)
	subscription, err := env.L2.Client.SubscribeFilterLogs(env.Ctx, ethereum.FilterQuery{}, logChan)
	env.Require(err)
	defer subscription.Unsubscribe()

	tx, err := arbSys.WithdrawEth(&auth, common.Address{})
	env.Require(err)
	receipt := env.L2.EnsureTxSucceeded(tx)
	env.Len(receipt.Logs, 1, "WithdrawEth logs")

	var subscriptionLog types.Log
	waitCtx, cancel := context.WithTimeout(env.Ctx, systest.DefaultTxWaitTimeout)
	defer cancel()
	select {
	case subscriptionLog = <-logChan:
	case <-waitCtx.Done():
		env.Require(waitCtx.Err(), "waiting for log from subscription")
	}
	env.True(reflect.DeepEqual(*receipt.Logs[0], subscriptionLog), "receipt log %v is different than subscription log %v", *receipt.Logs[0], subscriptionLog)
	_, err = env.L2.Client.BlockByHash(env.Ctx, subscriptionLog.BlockHash)
	env.Require(err)
}

func testRunIpcRpc(env *systest.Env) {
	client, err := ethclient.Dial(env.L2.Stack.IPCEndpoint())
	env.Require(err)
	client.Close()
}

func testRunGetL1ConfirmationsForL2(env *systest.Env) {
	// The arb_getL1Confirmations RPC reads parent chain headers, so the L1 reader needs one first.
	headerCh, unsubscribe := env.L2.Consensus.L1Reader.Subscribe(true)
	defer unsubscribe()
	waitCtx, cancel := context.WithTimeout(env.Ctx, systest.DefaultTxWaitTimeout)
	defer cancel()
	select {
	case <-headerCh:
	case <-waitCtx.Done():
		env.Require(waitCtx.Err(), "waiting for the L1 reader to read a header")
	}

	nodeInterface, err := node_interfacegen.NewNodeInterface(types.NodeInterfaceAddress, env.L2.Client)
	env.Require(err)
	genesisBlock, err := env.L2.Client.BlockByNumber(env.Ctx, big.NewInt(0))
	env.Require(err)

	const numTransactions = 100
	confsNodeInterface, confsRPC := getL1Confirmations(env, nodeInterface, genesisBlock)
	env.True(confsNodeInterface < numTransactions && confsRPC < numTransactions,
		"L1 confirmations for genesis are already nodeInterface=%d, rpc=%d, at or over %d", confsNodeInterface, confsRPC, numTransactions)

	env.L1.AdvanceBlocks(numTransactions)

	confsNodeInterface, confsRPC = getL1Confirmations(env, nodeInterface, genesisBlock)
	// Allow a gap of 10 for asynchronicity, just in case
	env.True(confsNodeInterface+10 >= numTransactions && confsRPC+10 >= numTransactions,
		"L1 confirmations for genesis are only nodeInterface=%d, rpc=%d, below %d", confsNodeInterface, confsRPC, numTransactions)
}

func getL1Confirmations(env *systest.Env, nodeInterface *node_interfacegen.NodeInterface, block *types.Block) (uint64, uint64) {
	confsNodeInterface, err := nodeInterface.GetL1Confirmations(&bind.CallOpts{Context: env.Ctx}, block.Hash())
	env.Require(err, "NodeInterface.GetL1Confirmations")
	var confsRPC uint64
	env.Require(env.L2.Client.Client().CallContext(env.Ctx, &confsRPC, "arb_getL1Confirmations", block.Number()), "arb_getL1Confirmations")
	return confsNodeInterface, confsRPC
}

func testRunParentChainEthConfigPolling(env *systest.Env) {
	testConfig := parent.Config{ConfigPollInterval: 100 * time.Millisecond}
	pc := parent.NewParentChainWithConfig(env.Ctx, env.L1.ChainID(), env.L2.Consensus.L1Reader, func() *parent.Config { return &testConfig })
	pc.Start(env.Ctx)
	defer pc.StopAndWait()

	var blobConfig *params.BlobConfig
	env.WaitFor("parent chain blob config from L1 eth_config", func() bool {
		blobConfig = pc.CachedBlobConfig()
		return blobConfig != nil
	})

	// Osaka carries no blob schedule entry of its own, so the Prague blob config
	// is what the external L1 reports under every preset in l1-forks.json and
	// this expectation needs no fork guard.
	expected := params.DefaultPragueBlobConfig
	env.Equal(expected.Target, blobConfig.Target, "blob config target")
	env.Equal(expected.Max, blobConfig.Max, "blob config max")
	env.Equal(expected.UpdateFraction, blobConfig.UpdateFraction, "blob config update fraction")

	maxBlobGas, err := pc.MaxBlobGasPerBlock(env.Ctx, nil)
	env.Require(err)
	// #nosec G115
	env.Equal(uint64(expected.Max)*params.BlobTxBlobGasPerBlob, maxBlobGas, "MaxBlobGasPerBlock")
}

func testRunTimeboostedFieldInReceiptsObject(env *systest.Env) {
	l2rpc := env.L2.Client.Client()
	// Extra timeboosted field in pointer form to check for its existence
	type timeboostedFromReceipt struct {
		Timeboosted *bool `json:"timeboosted"`
	}
	blockTimeboosted := func(number uint64) []*bool {
		var receipts []timeboostedFromReceipt
		// #nosec G115
		env.Require(l2rpc.CallContext(env.Ctx, &receipts, "eth_getBlockReceipts", rpc.BlockNumber(number)))
		fields := make([]*bool, len(receipts))
		for i, receipt := range receipts {
			fields[i] = receipt.Timeboosted
		}
		return fields
	}
	txTimeboosted := func(hash common.Hash) *bool {
		var receipt timeboostedFromReceipt
		env.Require(l2rpc.CallContext(env.Ctx, &receipt, "eth_getTransactionReceipt", hash))
		return receipt.Timeboosted
	}
	transfer := func() *types.Receipt {
		_, receipt := env.L2.TransferBalance("Owner", "User", big.NewInt(1e18))
		return receipt
	}

	const blockNum = uint64(2)
	env.L2.Info.GenerateAccount("User")
	for transfer().BlockNumber.Uint64() < blockNum {
	}

	consensusDB := env.L2.Consensus.ConsensusDB
	for i := uint64(1); i < blockNum; i++ {
		// Clean BlockMetadata from consensusDB so that we can modify it at will
		env.Require(consensusDB.Delete(read.Key(schema.BlockMetadataInputFeedPrefix, i)))
	}

	block, err := env.L2.Client.BlockByNumber(env.Ctx, new(big.Int).SetUint64(blockNum))
	env.Require(err)
	env.Len(block.Transactions(), 2, "transactions in the second block")

	// Set first tx (internal tx anyway) to not timeboosted and Second one to timeboosted- BlockMetadata (in bits)-> 00000000 00000010
	env.Require(consensusDB.Put(read.Key(schema.BlockMetadataInputFeedPrefix, blockNum), []byte{0, 2}))
	fields := blockTimeboosted(blockNum)
	env.True(fields[0] != nil && fields[1] != nil, "timeboosted field should exist in the receipt object of both- first and second txs")
	env.True(!*fields[0], "first tx was not timeboosted, but the field indicates otherwise")
	env.True(*fields[1], "second tx was timeboosted, but the field indicates otherwise")
	// Check that timeboosted is accurate for eth_getTransactionReceipt as well
	for i, want := range []bool{false, true} {
		field := txTimeboosted(block.Transactions()[i].Hash())
		env.NotNil(field, "timeboosted field should exist in the receipt object of tx %d", i)
		env.Equal(want, *field, "timeboosted field of tx %d", i)
	}

	// Check that timeboosted field shouldn't exist for any txs of block=1, as this block doesn't have blockMetadata
	block, err = env.L2.Client.BlockByNumber(env.Ctx, common.Big1)
	env.Require(err)
	env.Len(block.Transactions(), 2, "transactions in the first block")
	env.Equal([]*bool{nil, nil}, blockTimeboosted(1), "timeboosted fields of the first block")
	for i, tx := range block.Transactions() {
		env.True(txTimeboosted(tx.Hash()) == nil, "timeboosted field shouldn't exist in the receipt object of tx %d", i)
	}

	latest := transfer().BlockNumber.Uint64()
	fields = blockTimeboosted(latest)
	env.Len(fields, 2, "receipts in the latest block")
	for i, field := range fields {
		env.True(field != nil && !*field, "timeboosted field of tx %d should exist and be false", i)
	}
}
