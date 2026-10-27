// Copyright 2023-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbtest

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/util/testhelpers/env"
)

func makeSomeTransfers(t *testing.T, ctx context.Context, builder *NodeBuilder, txCount uint64) {
	var txs []*types.Transaction
	for i := uint64(0); i < txCount; i++ {
		tx := builder.L2Info.PrepareTx("Owner", "User2", builder.L2Info.TransferGas, common.Big1, nil)
		txs = append(txs, tx)
		err := builder.L2.Client.SendTransaction(ctx, tx)
		Require(t, err)
	}
	for _, tx := range txs {
		_, err := builder.L2.EnsureTxSucceeded(tx)
		Require(t, err)
	}
}

func buildWithHistory(t *testing.T, ctx context.Context, builder *NodeBuilder, blockCount uint64) func() {
	t.Helper()
	cleanup := builder.Build(t)
	builder.L2Info.GenerateAccount("User2")
	makeSomeTransfers(t, ctx, builder, blockCount)
	return cleanup
}

func testSkippingSavingStateAndRecreatingAfterRestart(t *testing.T, cacheConfig *gethexec.CachingConfig, txCount int) {
	maxRecreateStateDepth := int64(30 * 1000 * 1000)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Dozens of parallel subtest sequencers push sends past the 5 s queue timeout.
	builder := NewNodeBuilder(ctx).DefaultConfig(t, false).WithDatabase(rawdb.DBPebble).DontParalellise()

	builder.execConfig.RPC.MaxRecreateStateDepth = maxRecreateStateDepth
	builder.execConfig.Sequencer.MaxBlockSpeed = 5 * time.Millisecond
	builder.execConfig.Sequencer.MaxTxDataSize = 150 // 1 test tx ~= 110
	builder.execConfig.Caching = *cacheConfig

	skipBlocks := cacheConfig.MaxNumberOfBlocksToSkipStateSaving
	skipGas := cacheConfig.MaxAmountOfGasToSkipStateSaving

	cleanup := builder.Build(t)
	defer cleanup()

	client := builder.L2.Client
	l2info := builder.L2Info
	builtHead, err := client.BlockNumber(ctx)
	Require(t, err)

	l2info.GenerateAccount("User2")
	// #nosec G115
	for i := builtHead; i < uint64(txCount)+builtHead; i++ {
		tx := l2info.PrepareTx("Owner", "User2", l2info.TransferGas, common.Big1, nil)
		err := client.SendTransaction(ctx, tx)
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, client, tx)
		Require(t, err)
		// #nosec G115
		if have, want := receipt.BlockNumber.Uint64(), uint64(i)+1; have != want {
			Fatal(t, "internal test error - tx got included in unexpected block number, have:", have, "want:", want)
		}
	}
	bc := builder.L2.ExecNode.Backend.ArbInterface().BlockChain()
	currentHeader := bc.CurrentBlock()
	if currentHeader == nil {
		Fatal(t, "missing current block")
	}
	lastBlock := currentHeader.Number.Uint64()
	// #nosec G115
	if want := builtHead + uint64(txCount); lastBlock < want {
		Fatal(t, "internal test error - not enough blocks produced during preparation, want:", want, "have:", lastBlock)
	}
	expectedBalance, err := client.BalanceAt(ctx, GetTestAddressForAccountName(t, "User2"), new(big.Int).SetUint64(lastBlock))
	Require(t, err)

	builder.RestartL2Node(t)
	t.Log("restarted the node")

	client = builder.L2.Client
	bc = builder.L2.ExecNode.Backend.ArbInterface().BlockChain()
	gas := skipGas
	blocks := skipBlocks
	// The node commits the state of the first block it processes and counts the
	// skips from there, so the walk starts at that block rather than at the head
	// Build left, whose state may have been skipped.
	// #nosec G115
	for i := bc.Config().ArbitrumChainParams.GenesisBlockNum + 1; i <= builtHead+uint64(txCount); i++ {
		block := bc.GetBlockByNumber(i)
		if block == nil {
			Fatal(t, "header not found for block number:", i)
			continue
		}
		gas += block.GasUsed()
		_, err := bc.StateAt(block.Root(), block.Number(), block.Time())
		blocks++
		if (skipBlocks == 0 && skipGas == 0) || (skipBlocks != 0 && blocks > skipBlocks) || (skipGas != 0 && gas > skipGas) {
			if err != nil {
				t.Log("blocks:", blocks, "skipBlocks:", skipBlocks, "gas:", gas, "skipGas:", skipGas)
			}
			Require(t, err, "state not found, root:", block.Root(), "blockNumber:", i, "blockHash", block.Hash(), "err:", err)
			gas = 0
			blocks = 0
		} else {
			// #nosec G115
			if int(i) >= int(lastBlock)-int(cacheConfig.BlockCount) {
				// skipping nonexistence check - the state might have been saved on node shutdown
				continue
			}
			if err == nil {
				t.Log("blocks:", blocks, "skipBlocks:", skipBlocks, "gas:", gas, "skipGas:", skipGas)
				Fatal(t, "state shouldn't be available, root:", block.Root(), "blockNumber:", i, "blockHash", block.Hash())
			}
			expectedErr := &trie.MissingNodeError{}
			if !errors.As(err, &expectedErr) {
				Fatal(t, "getting state failed with unexpected error, root:", block.Root(), "blockNumber:", i, "blockHash:", block.Hash(), "err:", err)
			}
		}
	}
	// #nosec G115
	for i := builtHead + 1; i <= builtHead+uint64(txCount); i += max(1, i%10) {
		_, err = client.BalanceAt(ctx, GetTestAddressForAccountName(t, "User2"), new(big.Int).SetUint64(i))
		if err != nil {
			t.Log("skipBlocks:", skipBlocks, "skipGas:", skipGas)
		}
		Require(t, err)
	}

	balance, err := client.BalanceAt(ctx, GetTestAddressForAccountName(t, "User2"), new(big.Int).SetUint64(lastBlock))
	Require(t, err)
	if balance.Cmp(expectedBalance) != 0 {
		Fatal(t, "unexpected balance result for last block, want: ", expectedBalance, " have: ", balance)
	}
}

func TestSkippingSavingStateAndRecreatingAfterRestart(t *testing.T) {
	if env.GetTestStateScheme() == rawdb.PathScheme {
		t.Skip("skipping state saving is hash scheme only")
	}
	cacheConfig := gethexec.DefaultCachingConfig
	cacheConfig.StateScheme = rawdb.HashScheme
	cacheConfig.Archive = true
	cacheConfig.SnapshotCache = 0 // disable snapshots
	cacheConfig.BlockAge = 0      // use only Caching.BlockCount to keep only last N blocks in dirties cache, no matter how new they are

	runTestCase := func(t *testing.T, cacheConfig gethexec.CachingConfig, txes int) {
		t.Run(fmt.Sprintf("skip-blocks-%d-skip-gas-%d-txes-%d", cacheConfig.MaxNumberOfBlocksToSkipStateSaving, cacheConfig.MaxAmountOfGasToSkipStateSaving, txes), func(t *testing.T) {
			testSkippingSavingStateAndRecreatingAfterRestart(t, &cacheConfig, txes)
		})
	}

	// test defaults
	runTestCase(t, cacheConfig, 512)

	cacheConfig.MaxNumberOfBlocksToSkipStateSaving = 127
	cacheConfig.MaxAmountOfGasToSkipStateSaving = 0
	runTestCase(t, cacheConfig, 512)

	cacheConfig.MaxNumberOfBlocksToSkipStateSaving = 0
	cacheConfig.MaxAmountOfGasToSkipStateSaving = 15 * 1000 * 1000
	runTestCase(t, cacheConfig, 512)

	cacheConfig.MaxNumberOfBlocksToSkipStateSaving = 127
	cacheConfig.MaxAmountOfGasToSkipStateSaving = 15 * 1000 * 1000
	runTestCase(t, cacheConfig, 512)

	// lower number of blocks in triegc below 100 blocks, to be able to check for nonexistence in testSkippingSavingStateAndRecreatingAfterRestart (it doesn't check last BlockCount blocks as some of them may be persisted on node shutdown)
	cacheConfig.BlockCount = 16

	testBlockGas := uint64(925000) // one test block ~ 925000 gas
	skipBlockValues := []uint64{0, 1, 2, 3, 5, 21, 51, 100, 101}
	var skipGasValues []uint64
	for _, i := range skipBlockValues {
		skipGasValues = append(skipGasValues, i*testBlockGas)
	}
	for _, skipGas := range skipGasValues {
		for _, skipBlocks := range skipBlockValues[:len(skipBlockValues)-2] {
			cacheConfig.MaxAmountOfGasToSkipStateSaving = skipGas
			// #nosec G115
			cacheConfig.MaxNumberOfBlocksToSkipStateSaving = uint32(skipBlocks)
			runTestCase(t, cacheConfig, 100)
		}
	}
}
