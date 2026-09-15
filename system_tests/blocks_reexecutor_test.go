// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbtest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"

	blocksreexecutor "github.com/offchainlabs/nitro/blocks_reexecutor"
)

func TestBlocksReExecutorModes(t *testing.T) {
	testBlocksReExecutorModes(t, false)
}

func TestBlocksReExecutorMultipleRanges(t *testing.T) {
	testBlocksReExecutorModes(t, true)
}

func testBlocksReExecutorModes(t *testing.T, onMultipleRanges bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false)
	// For now PathDB is not supported
	builder.RequireScheme(t, rawdb.HashScheme)

	// This allows us to see reexecution of multiple ranges
	if onMultipleRanges {
		builder.execConfig.Caching.Archive = true
	}
	cleanup := builder.Build(t)
	defer cleanup()

	l2info := builder.L2Info
	client := builder.L2.Client
	blockchain := builder.L2.ExecNode.Backend.ArbInterface().BlockChain()

	l2info.GenerateAccount("User2")
	genesis, err := client.BlockNumber(ctx)
	Require(t, err)
	for i := genesis; i < genesis+100; i++ {
		tx := l2info.PrepareTx("Owner", "User2", l2info.TransferGas, common.Big1, nil)
		err := client.SendTransaction(ctx, tx)
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, client, tx)
		Require(t, err)
		if have, want := receipt.BlockNumber.Uint64(), uint64(i)+1; have != want {
			Fatal(t, "internal test error - tx got included in unexpected block number, have:", have, "want:", want)
		}
	}

	// Set Blocks config field if running blocks reexecution on multiple ranges
	c := blocksreexecutor.TestConfig
	c.ValidateMultiGas = true
	if onMultipleRanges {
		c.Blocks = `[[0, 29], [30, 59], [60, 99]]`
	}

	// Reexecute blocks at mode full
	c.MinBlocksPerThread = 10
	Require(t, c.Validate())
	executorFull, err := blocksreexecutor.New(&c, blockchain, builder.L2.ExecNode.ExecutionDB)
	Require(t, err)
	executorFull.Start(ctx)
	err = executorFull.WaitForReExecution(ctx)
	Require(t, err)

	// Reexecute blocks at mode random
	c.Mode = "random"
	c.MinBlocksPerThread = 20
	Require(t, c.Validate())
	executorRandom, err := blocksreexecutor.New(&c, blockchain, builder.L2.ExecNode.ExecutionDB)
	Require(t, err)
	executorRandom.Start(ctx)
	err = executorRandom.WaitForReExecution(ctx)
	Require(t, err)
}

func TestBlocksReExecutorContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false)
	builder.RequireScheme(t, rawdb.HashScheme)
	cleanup := builder.Build(t)
	defer cleanup()

	l2info := builder.L2Info
	client := builder.L2.Client
	blockchain := builder.L2.ExecNode.Backend.ArbInterface().BlockChain()

	// Create blocks so the reexecutor has work to do
	l2info.GenerateAccount("User2")
	genesis, err := client.BlockNumber(ctx)
	Require(t, err)
	for i := genesis; i < genesis+100; i++ {
		tx := l2info.PrepareTx("Owner", "User2", l2info.TransferGas, common.Big1, nil)
		err := client.SendTransaction(ctx, tx)
		Require(t, err)
		_, err = EnsureTxSucceeded(ctx, client, tx)
		Require(t, err)
	}

	c := blocksreexecutor.TestConfig
	c.MinBlocksPerThread = 5
	c.Room = 4
	Require(t, c.Validate())
	executor, err := blocksreexecutor.New(&c, blockchain, builder.L2.ExecNode.ExecutionDB)
	Require(t, err)

	// Use a separate context for the reexecutor so we can cancel it independently.
	execCtx, execCancel := context.WithCancel(ctx)
	executor.Start(execCtx)

	// Cancel immediately to exercise the drain loop under cancellation.
	execCancel()

	err = executor.WaitForReExecution(execCtx)
	if err == nil {
		// Cancellation raced with completion — both outcomes are acceptable.
		t.Log("reexecution completed before cancellation took effect")
	} else if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled or nil, got: %v", err)
	}
	executor.StopAndWait()
}

func assertStateOnDiskForBlockRange(t *testing.T, bc *core.BlockChain, from, offset uint64) {
	t.Helper()
	for i := from; i <= from+offset; i++ {
		header := bc.GetHeaderByNumber(i)
		if !rawdb.HasLegacyTrieNode(bc.TrieDB().Disk(), header.Root) {
			Fatal(t, "expected state on disk for blockNumber:", header.Number, "root:", header.Root)
		}
	}
}

func assertNoStateOnDiskForBlockRange(t *testing.T, bc *core.BlockChain, from, offset uint64) {
	t.Helper()
	for blockNum := from; blockNum <= from+offset; blockNum++ {
		header := bc.GetHeaderByNumber(blockNum)
		if rawdb.HasLegacyTrieNode(bc.TrieDB().Disk(), header.Root) {
			Fatal(t, "expected no state on disk for blockNumber:", header.Number, "root:", header.Root)
		}
	}
}

func TestBlocksReExecutorCommitState(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false).WithDatabase(rawdb.DBPebble)
	// For now PathDB is not supported
	builder.RequireScheme(t, rawdb.HashScheme)

	maxNumberOfBlocksToSkipStateSaving := uint32(150)

	// 1. Setup builder to be run in sparse archive mode
	builder.execConfig.Caching.Archive = true
	builder.execConfig.Caching.SnapshotCache = 0 // disable snapshots
	builder.execConfig.Caching.BlockAge = 0
	builder.execConfig.Caching.MaxNumberOfBlocksToSkipStateSaving = maxNumberOfBlocksToSkipStateSaving
	builder.execConfig.Caching.MaxAmountOfGasToSkipStateSaving = 0

	maxRecreateStateDepth := int64(100 * 1000 * 1000)

	builder.execConfig.RPC.MaxRecreateStateDepth = maxRecreateStateDepth
	builder.execConfig.Sequencer.MaxBlockSpeed = 5 * time.Millisecond
	builder.execConfig.Sequencer.MaxTxDataSize = 150

	cleanup := builder.Build(t)
	defer cleanup()

	l2info := builder.L2Info
	client := builder.L2.Client
	blockchain := builder.L2.ExecNode.Backend.ArbInterface().BlockChain()

	// 2. Create about 500 blocks
	l2info.GenerateAccount("User2")
	genesis, err := client.BlockNumber(ctx)
	Require(t, err)
	for i := genesis; i < genesis+900; i++ {
		tx := l2info.PrepareTx("Owner", "User2", l2info.TransferGas, common.Big1, nil)
		err := client.SendTransaction(ctx, tx)
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, client, tx)
		Require(t, err)
		if have, want := receipt.BlockNumber.Uint64(), uint64(i)+1; have != want {
			Fatal(t, "internal test error - tx got included in unexpected block number, have:", have, "want:", want)
		}
	}

	bc := builder.L2.ExecNode.Backend.ArbInterface().BlockChain()

	// 3. Assert that sparse archive left no state on disk in 140 block windows
	offset := uint64(maxNumberOfBlocksToSkipStateSaving - 10)
	assertNoStateOnDiskForBlockRange(t, bc, 2, offset)
	assertNoStateOnDiskForBlockRange(t, bc, 160, offset)
	assertNoStateOnDiskForBlockRange(t, bc, 310, offset)
	assertNoStateOnDiskForBlockRange(t, bc, 460, offset)
	assertNoStateOnDiskForBlockRange(t, bc, 610, offset)

	// 4. We first run BlocksReExecutor with CommitStateToDisk set to false to make sure
	// BlocksReExecutor does not commit state to disk
	c := blocksreexecutor.TestConfig
	c.ValidateMultiGas = true
	c.Blocks = `[[0, 42], [110, 160], [180, 200], [480, 580]]`
	// We don't need to explicit set it to false since default is false, but we want to be explicit
	c.CommitStateToDisk = false

	// Reexecute blocks at mode full
	c.MinBlocksPerThread = 10
	Require(t, c.Validate())
	executorFull, err := blocksreexecutor.New(&c, blockchain, builder.L2.ExecNode.ExecutionDB)
	Require(t, err)
	executorFull.Start(ctx)
	err = executorFull.WaitForReExecution(ctx)
	Require(t, err)

	// 5. Now that we have run Block Re-executor CommitStateToDisk set to false
	// we should expect state to NOT be present on disk for those same blocks
	assertNoStateOnDiskForBlockRange(t, bc, 2, offset)
	assertNoStateOnDiskForBlockRange(t, bc, 160, offset)
	assertNoStateOnDiskForBlockRange(t, bc, 310, offset)
	assertNoStateOnDiskForBlockRange(t, bc, 460, offset)
	assertNoStateOnDiskForBlockRange(t, bc, 610, offset)

	// 6. Now we run BlocksReExecutor with CommitStateToDisk set to true to make sure
	// BlocksReExecutor does indeed commit state of c.Blocks to disk.
	// We don't set c.Blocks since we want to use the same blocks range
	c.CommitStateToDisk = true
	Require(t, c.Validate())
	executorFullCommit, err := blocksreexecutor.New(&c, blockchain, builder.L2.ExecNode.ExecutionDB)
	Require(t, err)
	executorFullCommit.Start(ctx)
	err = executorFullCommit.WaitForReExecution(ctx)
	Require(t, err)

	// 6. Now that we have run Block Re-executor with CommitStateToDisk set to true
	// we should expect state to be present on disk for the ranges we set for c.Blocks
	assertStateOnDiskForBlockRange(t, bc, 2, 190)
	assertStateOnDiskForBlockRange(t, bc, 460, 120)

	// 7. Finally, make sure we haven't committed state for blocks not specified in c.Blocks range
	assertNoStateOnDiskForBlockRange(t, bc, 310, offset)
	assertNoStateOnDiskForBlockRange(t, bc, 581, 20)
	assertNoStateOnDiskForBlockRange(t, bc, 610, offset)
}
