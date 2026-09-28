// Copyright 2023-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbtest

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/offchainlabs/nitro/cmd/dbconv/dbconv"
	"github.com/offchainlabs/nitro/util/arbmath"
)

func TestDatabaseConversion(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	builder := NewNodeBuilder(ctx).DefaultConfig(t, false)
	builder.l2StackConfig.DBEngine = "leveldb"
	builder.l2StackConfig.Name = "db-conversion-test-l2"
	// currently only HashScheme supports archive mode
	if builder.execConfig.Caching.StateScheme == rawdb.HashScheme {
		builder.execConfig.Caching.Archive = true
	}
	cleanup := builder.Build(t)
	dataDir := builder.dataDir
	defer cleanup()
	builder.L2Info.GenerateAccount("User2")
	var txs []*types.Transaction
	for i := uint64(0); i < 51; i++ {
		tx := builder.L2Info.PrepareTx("Owner", "User2", builder.L2Info.TransferGas, common.Big1, nil)
		txs = append(txs, tx)
	}
	receipts := builder.L2.SendWaitTestTransactions(t, txs)
	lastBlockNumber := receipts[len(receipts)-1].BlockNumber.Uint64()
	block, err := builder.L2.Client.BlockByNumber(ctx, nil)
	Require(t, err)
	deadline := time.After(5 * time.Second)
	// make sure we get the last block in case API has a delayed view
	for block.NumberU64() < lastBlockNumber {
		select {
		case <-time.After(20 * time.Millisecond):
			block, err = builder.L2.Client.BlockByNumber(ctx, nil)
			Require(t, err)
		case <-deadline:
			t.Fatal("deadline exceeded while waiting for last block")
		}
	}
	finalizedBlockNumber := lastBlockNumber / 2
	finalizedBlock := builder.L2.ExecNode.Backend.BlockChain().GetBlockByNumber(finalizedBlockNumber)
	if finalizedBlock == nil {
		t.Fatalf("unable to get block by number")
	}
	builder.L2.ExecNode.Backend.BlockChain().SetFinalized(finalizedBlock.Header())

	// Poll for the background freezer to move finalized blocks to ancients.
	// The freezer runs on a 1-minute interval; allow up to 90 seconds.
	pollUntil(t, ctx, 90*time.Second, time.Second, "freezer to move finalized blocks to ancients", func() bool {
		ancients, err := builder.L2.ExecNode.ExecutionDB.Ancients()
		if err != nil {
			t.Logf("Ancients() error (will retry): %v", err)
			return false
		}
		return ancients == finalizedBlockNumber+1
	})
	user2Balance, err := builder.L2.Client.BalanceAt(ctx, builder.L2Info.GetAddress("User2"), block.Number())
	Require(t, err, "could not get balance for last block")
	ownerBalance, err := builder.L2.Client.BalanceAt(ctx, builder.L2Info.GetAddress("Owner"), block.Number())
	Require(t, err, "could not get balance for last block")

	builder.L2.cleanup()
	t.Log("stopped first node")

	instanceDir := filepath.Join(dataDir, builder.l2StackConfig.Name)
	for _, dbname := range []string{"l2chaindata", "arbitrumdata", "wasm"} {
		err := os.Rename(filepath.Join(instanceDir, dbname), filepath.Join(instanceDir, fmt.Sprintf("%s_old", dbname)))
		Require(t, err)
		t.Log("converting:", dbname)
		convConfig := dbconv.DefaultDBConvConfig
		convConfig.Src.Data = path.Join(instanceDir, fmt.Sprintf("%s_old", dbname))
		convConfig.Dst.Data = path.Join(instanceDir, dbname)
		conv := dbconv.NewDBConverter(&convConfig)
		err = conv.Convert(ctx)
		Require(t, err)
	}
	// move l2chaindata ancients to the destination directory
	err = os.Rename(
		path.Join(instanceDir, "l2chaindata_old", "ancient"),
		path.Join(instanceDir, "l2chaindata", "ancient"),
	)
	Require(t, err)

	builder.l2StackConfig.DBEngine = "pebble"
	builder.nodeConfig.ParentChainReader.Enable = false
	builder.withL1 = false
	builder.L2.cleanup = func() {}
	builder.RestartL2Node(t)
	t.Log("restarted the node")

	ancientsAfterRestart, err := builder.L2.ExecNode.ExecutionDB.Ancients()
	Require(t, err)
	if ancientsAfterRestart != finalizedBlockNumber+1 {
		t.Fatal("unexpected ancients count after restart, have:", ancientsAfterRestart, "want:", finalizedBlockNumber+1)
	}

	blockAfterRestart, err := builder.L2.Client.BlockByNumber(ctx, nil)
	Require(t, err)
	user2BalanceAfterRestart := builder.L2.GetBalance(t, builder.L2Info.GetAddress("User2"))
	ownerBalanceAfterRestart := builder.L2.GetBalance(t, builder.L2Info.GetAddress("Owner"))
	if block.Hash() != blockAfterRestart.Hash() {
		t.Fatal("block hash mismatch")
	}
	if !arbmath.BigEquals(user2Balance, user2BalanceAfterRestart) {
		t.Fatal("unexpected User2 balance, have:", user2BalanceAfterRestart, "want:", user2Balance)
	}
	if !arbmath.BigEquals(ownerBalance, ownerBalanceAfterRestart) {
		t.Fatal("unexpected Owner balance, have:", ownerBalanceAfterRestart, "want:", ownerBalance)
	}

	bc := builder.L2.ExecNode.Backend.ArbInterface().BlockChain()
	current := bc.CurrentBlock()
	if current == nil {
		Fatal(t, "failed to get current block header")
	}
	triedb := bc.TrieDB()
	visited := 0
	i := uint64(0)
	// don't query historical blocks when PathSchem is used
	if builder.execConfig.Caching.StateScheme == rawdb.PathScheme {
		i = current.Number.Uint64()
	}
	for ; i <= current.Number.Uint64(); i++ {
		header := bc.GetHeaderByNumber(i)
		_, err := bc.StateAt(header)
		Require(t, err)
		tr, err := trie.New(trie.TrieID(header.Root), triedb)
		Require(t, err)
		it, err := tr.NodeIterator(nil)
		Require(t, err)
		for it.Next(true) {
			visited++
		}
		Require(t, it.Error())
	}
	t.Log("visited nodes:", visited)

	tx := builder.L2Info.PrepareTx("Owner", "User2", builder.L2Info.TransferGas, common.Big1, nil)
	err = builder.L2.Client.SendTransaction(ctx, tx)
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)

}
