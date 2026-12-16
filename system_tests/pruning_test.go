// Copyright 2023-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbtest

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/cmd/conf"
	"github.com/offchainlabs/nitro/cmd/pruning"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

func countStateEntries(db ethdb.Iteratee) int {
	entries := 0
	it := db.NewIterator(nil, nil)
	for it.Next() {
		isCode, _ := rawdb.IsCodeKey(it.Key())
		if len(it.Key()) == common.HashLength || isCode {
			entries++
		}
	}
	it.Release()
	return entries
}

func TestPruningDBSizeReductionFullModeWithoutParallelStorageTraversal(t *testing.T) {
	runPruningDBSizeReductionTest(t, "full", false)
}

func TestPruningDBSizeReductionFullModeWithParallelStorageTraversal(t *testing.T) {
	runPruningDBSizeReductionTest(t, "full", true)
}

func TestPruningDBSizeReductionMinimalModeWithoutParallelStorageTraversal(t *testing.T) {
	runPruningDBSizeReductionTest(t, "minimal", false)
}

func TestPruningDBSizeReductionMinimalModeWithParallelStorageTraversal(t *testing.T) {
	runPruningDBSizeReductionTest(t, "minimal", true)
}

func runPruningDBSizeReductionTest(t *testing.T, mode string, pruneParallelStorageTraversal bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true).WithDatabase(rawdb.DBPebble)
	// PathScheme prunes the state trie by itself, so only HashScheme should be tested
	builder.RequireScheme(t, rawdb.HashScheme)

	builder.nodeConfig.ParentChainReader.UseFinalityData = true
	builder.nodeConfig.BlockValidator.Enable = true

	_ = builder.Build(t)
	l2cleanupDone := false
	defer func() {
		if !l2cleanupDone {
			builder.L2.cleanup()
		}
		builder.L1.cleanup()
	}()
	builder.L2Info.GenerateAccount("User2")
	var txs []*types.Transaction
	for i := uint64(0); i < 200; i++ {
		tx := builder.L2Info.PrepareTx("Owner", "User2", builder.L2Info.TransferGas, common.Big1, nil)
		txs = append(txs, tx)
		err := builder.L2.Client.SendTransaction(ctx, tx)
		Require(t, err)
	}
	for _, tx := range txs {
		_, err := builder.L2.EnsureTxSucceeded(tx)
		Require(t, err)
	}

	l2cleanupDone = true
	builder.StopL2ForRestart(ctx)
	t.Log("stopped l2 node")

	// The pruner keeps one recent state, at a fixed depth below the block the node stopped at.
	// That block is read from the stopped database: a number read from the running node can be
	// behind it, and the restarted node passes through that number while it is still replaying.
	var headAtStop uint64
	func() {
		stack, err := node.New(builder.l2StackConfig)
		Require(t, err)
		defer stack.Close()
		persistentConfig := conf.PersistentConfigDefault
		Require(t, persistentConfig.Pebble.ResolveWithStateScheme(builder.execConfig.Caching.StateScheme))
		executionDB, err := stack.OpenDatabaseWithOptions("l2chaindata", node.DatabaseOptions{MetricsNamespace: "l2chaindata/", PebbleExtraOptions: persistentConfig.Pebble.ExtraOptions("l2chaindata")})
		Require(t, err)
		defer executionDB.Close()
		headBlock := rawdb.ReadHeadBlock(executionDB)
		if headBlock == nil {
			Fatal(t, "the stopped node's database has no head block")
		}
		headAtStop = headBlock.NumberU64()
		executionDBEntriesBeforePruning := countStateEntries(executionDB)

		prand := testhelpers.NewPseudoRandomDataSource(t, 1)
		var testKeys [][]byte
		for i := 0; i < 100; i++ {
			// generate test keys with length of hash to emulate legacy state trie nodes
			testKeys = append(testKeys, prand.GetHash().Bytes())
		}
		for _, key := range testKeys {
			err = executionDB.Put(key, common.FromHex("0xdeadbeef"))
			Require(t, err)
		}
		for _, key := range testKeys {
			if has, _ := executionDB.Has(key); !has {
				Fatal(t, "internal test error - failed to check existence of test key")
			}
		}

		initConfig := conf.InitConfigDefault
		initConfig.Prune = mode
		initConfig.PruneParallelStorageTraversal = pruneParallelStorageTraversal
		coreCacheConfig := gethexec.DefaultCacheConfigFor(&builder.execConfig.Caching)
		err = pruning.PruneExecutionDB(ctx, executionDB, stack, &initConfig, coreCacheConfig, &persistentConfig, builder.L1.Client, *builder.L2.ConsensusNode.DeployInfo, false)
		Require(t, err)

		for _, key := range testKeys {
			if has, _ := executionDB.Has(key); has {
				Fatal(t, "test key hasn't been pruned as expected")
			}
		}

		executionDBEntriesAfterPruning := countStateEntries(executionDB)
		t.Log("db entries pre-pruning:", executionDBEntriesBeforePruning)
		t.Log("db entries post-pruning:", executionDBEntriesAfterPruning)

		if executionDBEntriesAfterPruning >= executionDBEntriesBeforePruning {
			Fatal(t, "The db doesn't have less entries after pruning then before. Before:", executionDBEntriesBeforePruning, "After:", executionDBEntriesAfterPruning)
		}
	}()

	testClient, cleanup := builder.Build2ndNode(t, &SecondNodeParams{stackConfig: builder.l2StackConfig})
	defer cleanup()

	waitForChainToCatchUp(t, ctx, testClient, headAtStop)

	bc := testClient.ExecNode.Backend.ArbInterface().BlockChain()
	triedb := bc.TrieDB()
	var start uint64
	if headAtStop+1 >= builder.execConfig.Caching.BlockCount {
		start = headAtStop + 1 - builder.execConfig.Caching.BlockCount
	} else {
		start = 0
	}
	for i := start; i <= headAtStop; i++ {
		header := bc.GetHeaderByNumber(i)
		if header == nil {
			t.Fatalf("missing header for block %d", i)
		}
		_, err := bc.StateAt(header.Root, header.Number, header.Time)
		Require(t, err)
		tr, err := trie.New(trie.TrieID(header.Root), triedb)
		Require(t, err)
		it, err := tr.NodeIterator(nil)
		Require(t, err)
		for it.Next(true) {
		}
		Require(t, it.Error())
	}

	tx := builder.L2Info.PrepareTx("Owner", "User2", builder.L2Info.TransferGas, common.Big1, nil)
	err := testClient.Client.SendTransaction(ctx, tx)
	Require(t, err)
	_, err = testClient.EnsureTxSucceeded(tx)
	Require(t, err)
}

func TestPruningStateAvailabilityValidator(t *testing.T) {
	runPruningStateAvailabilityTest(t, "validator")
}

func TestPruningStateAvailabilityMinimal(t *testing.T) {
	runPruningStateAvailabilityTest(t, "minimal")
}

func TestPruningStateAvailabilityFull(t *testing.T) {
	runPruningStateAvailabilityTest(t, "full")
}

func runPruningStateAvailabilityTest(t *testing.T, mode string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true).WithDatabase(rawdb.DBPebble)
	// PathScheme prunes the state trie by itself, so only HashScheme should be tested
	builder.RequireScheme(t, rawdb.HashScheme)

	builder.nodeConfig.ParentChainReader.UseFinalityData = false
	builder.nodeConfig.BlockValidator.Enable = true
	// How many blocks to keep in recent block state tries after node restart
	blocksToKeepAfterRestart := uint64(48)
	builder.execConfig.Caching.BlockCount = blocksToKeepAfterRestart
	builder.DontParalellise()

	_ = builder.Build(t)
	l2cleanupDone := false
	defer func() {
		if !l2cleanupDone {
			builder.L2.cleanup()
		}
		builder.L1.cleanup()
	}()
	builder.L2Info.GenerateAccount("User2")

	numOfBlocksToGenerate := 300

	generateBlocks(t, ctx, builder, builder.L2, numOfBlocksToGenerate)

	safeMsgIdx := arbutil.MessageIndex(260)
	safeMsgResult, err := builder.L2.ExecNode.ResultAtMessageIndex(safeMsgIdx).Await(ctx)
	Require(t, err)
	safeFinalityData := arbutil.FinalityData{
		MsgIdx:    safeMsgIdx,
		BlockHash: safeMsgResult.BlockHash,
	}

	finalizedMsgIdx := arbutil.MessageIndex(250)
	finalizedMsgResult, err := builder.L2.ExecNode.ResultAtMessageIndex(finalizedMsgIdx).Await(ctx)
	Require(t, err)
	finalizedFinalityData := arbutil.FinalityData{
		MsgIdx:    finalizedMsgIdx,
		BlockHash: finalizedMsgResult.BlockHash,
	}

	validatedMsgIdx := arbutil.MessageIndex(140)
	validatedMsgResult, err := builder.L2.ExecNode.ResultAtMessageIndex(validatedMsgIdx).Await(ctx)
	Require(t, err)
	validatedFinalityData := arbutil.FinalityData{
		MsgIdx:    validatedMsgIdx,
		BlockHash: validatedMsgResult.BlockHash,
	}

	err = builder.L2.ExecNode.SyncMonitor.SetFinalityData(builder.L2.ExecNode.ExecutionDB, &safeFinalityData, &finalizedFinalityData, &validatedFinalityData)
	Require(t, err)

	lastBlock, err := builder.L2.Client.BlockNumber(ctx)
	Require(t, err)

	expectedFinalizedBlockHash := rawdb.ReadFinalizedBlockHash(builder.L2.ExecNode.ExecutionDB)

	finalizedBlock, err := builder.L2.Client.BlockByHash(ctx, expectedFinalizedBlockHash)
	Require(t, err)

	if lastBlock < finalizedBlock.Number().Uint64() {
		t.Fatalf("lastBlock: %d should have been greater than finalized block: %d", lastBlock, finalizedBlock.Number().Uint64())
	}

	// Since we're running a regular node (without archival mode), we manually commit
	// some of the trie nodes related to the block to test if prunning procedure indeed
	// deletes such blocks specified with the exception of last validate and finalized
	// blocks (if in "validator" mode)
	bc := builder.L2.ExecNode.Backend.ArbInterface().BlockChain()
	triedb := bc.TrieDB()

	for i := 1; i < numOfBlocksToGenerate; i++ {
		// #nosec G115
		header := bc.GetHeaderByNumber(uint64(i))
		err = triedb.Commit(header.Root, false)
		Require(t, err)
	}

	l2cleanupDone = true
	builder.StopL2ForRestart(ctx)
	t.Log("stopped l2 node")

	// blocksWithState tracks which blocks still have state roots on disk after pruning.
	// The pruner preserves state for explicitly requested important roots (genesis, validated,
	// finalized) and also for the bottom-most snapshot diff layer, whose block number cannot
	// be predicted exactly by the test.
	blocksWithState := make(map[int64]bool)
	func() {
		stack, err := node.New(builder.l2StackConfig)
		Require(t, err)
		defer stack.Close()
		persistentConfig := conf.PersistentConfigDefault
		Require(t, persistentConfig.Pebble.ResolveWithStateScheme(builder.execConfig.Caching.StateScheme))
		executionDB, err := stack.OpenDatabaseWithOptions("l2chaindata", node.DatabaseOptions{MetricsNamespace: "l2chaindata/", PebbleExtraOptions: persistentConfig.Pebble.ExtraOptions("l2chaindata")})
		Require(t, err)
		defer executionDB.Close()
		executionDBEntriesBeforePruning := countStateEntries(executionDB)

		// No need to check validated and finality data since we do that on TestPruningDBSizeReduction test

		initConfig := conf.InitConfigDefault
		initConfig.Prune = mode

		coreCacheConfig := gethexec.DefaultCacheConfigFor(&builder.execConfig.Caching)
		err = pruning.PruneExecutionDBWithDistance(ctx, executionDB, stack, &initConfig, coreCacheConfig, &persistentConfig, builder.L1.Client, *builder.L2.ConsensusNode.DeployInfo, false, 100)
		Require(t, err)

		// Delete the snapshot root so the 2nd node's blockchain initialization doesn't
		// try to rewind past the snapshot disk layer. Without this, the rewind goes much
		// further back than the nearest available state, causing the node to re-process
		// many blocks and regenerate their state in the trie dirty cache, which makes
		// BalanceAt succeed for blocks that should have been pruned.
		rawdb.DeleteSnapshotRoot(executionDB)

		executionDBEntriesAfterPruning := countStateEntries(executionDB)
		t.Log("db entries pre-pruning:", executionDBEntriesBeforePruning)
		t.Log("db entries post-pruning:", executionDBEntriesAfterPruning)

		if executionDBEntriesAfterPruning >= executionDBEntriesBeforePruning {
			Fatal(t, "The db doesn't have less entries after pruning then before. Before:", executionDBEntriesBeforePruning, "After:", executionDBEntriesAfterPruning)
		}

		// Record which blocks still have state after pruning so the verification
		// loop below can skip them (e.g. the snapshot-preserved block).
		// Scan up to the actual chain head in the DB (which may be higher than
		// lastBlock if more blocks were produced between reading lastBlock and stopping the node).
		headBlock := rawdb.ReadHeadBlock(executionDB)
		scanUntil := lastBlock
		if headBlock != nil && headBlock.NumberU64() > scanUntil {
			scanUntil = headBlock.NumberU64()
		}
		// #nosec G115
		for i := int64(1); i <= int64(scanUntil); i++ {
			// #nosec G115
			hash := rawdb.ReadCanonicalHash(executionDB, uint64(i))
			// #nosec G115
			header := rawdb.ReadHeader(executionDB, hash, uint64(i))
			if header != nil && rawdb.HasLegacyTrieNode(executionDB, header.Root) {
				blocksWithState[i] = true
			}
		}
		t.Log("blocks with state after pruning:", blocksWithState)
	}()

	// We could have restarted the same node, but spinning up a node with the same
	// executionDB simulates the desired scenario
	testClientL2, cleanup := builder.Build2ndNode(t, &SecondNodeParams{stackConfig: builder.l2StackConfig})
	defer cleanup()

	// We make sure that genesis block can be queried since it's always added as an important
	// root so it's trie node should not have been deleted
	_, err = testClientL2.Client.BalanceAt(ctx, builder.L2Info.GetAddress("User2"), big.NewInt(0))
	Require(t, err)

	// There's a separate mechanism that keeps recent block state tries in memory/database regardless
	// of whether they're marked as important roots. This is controlled by the BlockCount configuration
	// parameter (also known as TriesInMemory in the underlying blockchain config) The default value
	// for BlockCount is 128 but in this test we set to 48 (blocksToKeepAfterRestart)

	newLastBlock := waitForChainToCatchUp(t, ctx, testClientL2, lastBlock)

	// Every block falls into one of three deterministic categories:
	//
	//   1. "on disk": block ∈ blocksWithState → state preserved by pruner, must be accessible.
	//   2. "tries in memory": block was re-processed by the 2nd node AND is in the last
	//      blocksToKeepAfterRestart blocks → geth TriesInMemory guarantees the state is cached.
	//      Both conditions are required: blocks below the rewind point were never re-processed
	//      even if they'd fall inside the TriesInMemory window of the current head.
	//   3. "pruned": block ≤ highestPreservedBlock AND block ∉ blocksWithState → pruner deleted
	//      the state root AND the 2nd node did not re-process it (rewound to highestPreservedBlock).
	//
	// Blocks in (highestPreservedBlock, triesInMemStart) were re-processed but fell out of the
	// TriesInMemory window. They transiently sit in the trie dirty cache but can be evicted by
	// geth's GC at any time — a real non-determinism, so we don't assert on them.
	highestPreservedBlock := int64(0)
	for block := range blocksWithState {
		if block > highestPreservedBlock {
			highestPreservedBlock = block
		}
	}
	// #nosec G115
	triesInMemStart := int64(newLastBlock) - int64(blocksToKeepAfterRestart) + 1
	blockAccessible := func(blockIdx int64) bool {
		return blocksWithState[blockIdx] || (blockIdx > highestPreservedBlock && blockIdx >= triesInMemStart)
	}
	blockPruned := func(blockIdx int64) bool {
		return blockIdx <= highestPreservedBlock && !blocksWithState[blockIdx]
	}
	// #nosec G115
	for i := int64(1); i < int64(newLastBlock); i++ {
		switch {
		case blockAccessible(i):
			_, err = testClientL2.Client.BalanceAt(ctx, builder.L2Info.GetAddress("User2"), big.NewInt(i))
			Require(t, err, "expected state for block", i, "to be accessible")
		case blockPruned(i):
			_, err = testClientL2.Client.BalanceAt(ctx, builder.L2Info.GetAddress("User2"), big.NewInt(i))
			if err == nil {
				t.Fatalf("Expected balance retrieval to fail for block %d, but it succeeded", i)
			} else if !strings.Contains(err.Error(), "missing trie node") {
				t.Fatalf("Expected 'missing trie node' error for block %d, got: %v", i, err)
			}
		}
		// else: re-processed by 2nd node, dirty cache state is non-deterministic — skip.
	}

	// Last validated and last finalized have the same classification — they're just
	// specific block indices the test reports on explicitly.
	checkBlock := func(blockIdx arbutil.MessageIndex) {
		// #nosec G115
		idx := int64(blockIdx)
		switch {
		case blockAccessible(idx):
			_, err = testClientL2.Client.BalanceAt(ctx, builder.L2Info.GetAddress("User2"), big.NewInt(idx))
			Require(t, err, "expected state for block", blockIdx, "to be accessible")
		case blockPruned(idx):
			_, err = testClientL2.Client.BalanceAt(ctx, builder.L2Info.GetAddress("User2"), big.NewInt(idx))
			if err == nil {
				t.Fatalf("Expected balance retrieval to fail for block %d, but it succeeded", blockIdx)
			} else if !strings.Contains(err.Error(), "missing trie node") {
				t.Fatalf("Expected 'missing trie node' error for block %d, got: %v", blockIdx, err)
			}
		}
	}
	checkBlock(validatedMsgIdx)
	checkBlock(finalizedMsgIdx)
}

func waitForChainToCatchUp(t *testing.T, ctx context.Context, testClient *TestClient, lastBlock uint64) uint64 {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	currentBlock := uint64(0)
	var err error
	// wait for the chain to catch up
	for currentBlock < lastBlock {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for chain to catch up to block %d (currently at %d)", lastBlock, currentBlock)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context cancelled waiting for chain to catch up: %v", ctx.Err())
		default:
		}
		currentBlock, err = testClient.Client.BlockNumber(ctx)
		Require(t, err)
		time.Sleep(20 * time.Millisecond)
	}

	return currentBlock
}
