// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbtest

import (
	"bytes"
	"context"
	"encoding/binary"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbnode/db/schema"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/util/rpcclient"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

func dbKey(prefix []byte, pos uint64) []byte {
	var key []byte
	key = append(key, prefix...)
	data := make([]byte, 8)
	binary.BigEndian.PutUint64(data, pos)
	key = append(key, data...)
	return key
}

func TestTimeboostBulkBlockMetadataFetcher(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true)
	builder.nodeConfig.TransactionStreamer.TrackBlockMetadataFrom = 1
	builder.l2StackConfig.HTTPHost = "localhost"
	builder.l2StackConfig.HTTPModules = []string{"eth", "arb"}
	builder.execConfig.BlockMetadataApiCacheSize = 0 // Caching is disabled
	cleanupSeq := builder.Build(t)
	defer cleanupSeq()

	// Generate blocks until current block is > 20
	consensusDB := builder.L2.ConsensusNode.ConsensusDB
	builder.L2Info.GenerateAccount("User")
	user := builder.L2Info.GetDefaultTransactOpts("User", ctx)
	var latestL2 uint64
	var err error
	var lastTx *types.Transaction
	for i := 0; ; i++ {
		lastTx, _ = builder.L2.TransferBalanceTo(t, "Owner", util.RemapL1Address(user.From), big.NewInt(1e18), builder.L2Info)
		latestL2, err = builder.L2.Client.BlockNumber(ctx)
		Require(t, err)
		if latestL2 > uint64(20) {
			break
		}
	}
	var sampleBulkData []common.BlockMetadata
	for i := 1; i <= int(latestL2); i++ {
		// #nosec G115
		blockMetadata := []byte{0, uint8(i)}
		sampleBulkData = append(sampleBulkData, blockMetadata)
		// #nosec G115
		Require(t, consensusDB.Put(dbKey(schema.BlockMetadataInputFeedPrefix, uint64(i)), blockMetadata))
	}

	nodecfg := arbnode.ConfigDefaultL1NonSequencerTest()
	trackBlockMetadataFrom := uint64(3)
	nodecfg.TransactionStreamer.TrackBlockMetadataFrom = trackBlockMetadataFrom
	newNode, cleanupNewNode := builder.Build2ndNode(t, &SecondNodeParams{
		nodeConfig:  nodecfg,
		stackConfig: testhelpers.CreateStackConfigForTest(t.TempDir()),
	})
	defer cleanupNewNode()

	// Wait for second node to catchup via L1, since L1 doesn't have the blockMetadata, we ensure that messages are tracked with schema.MissingBlockMetadataInputFeedPrefix prefix
	_, err = WaitForTx(ctx, newNode.Client, lastTx.Hash(), time.Second*5)
	Require(t, err)

	consensusDB = newNode.ConsensusNode.ConsensusDB

	// Introduce fragmentation
	blocksWithBlockMetadata := []uint64{8, 9, 10, 14, 16}
	for _, key := range blocksWithBlockMetadata {
		Require(t, consensusDB.Put(dbKey(schema.BlockMetadataInputFeedPrefix, key), sampleBulkData[key-1]))
		Require(t, consensusDB.Delete(dbKey(schema.MissingBlockMetadataInputFeedPrefix, key)))
	}

	// Check if all block numbers with schema.MissingBlockMetadataInputFeedPrefix are present as keys in arbDB and that no keys with schema.BlockMetadataInputFeedPrefix
	iter := consensusDB.NewIterator(schema.BlockMetadataInputFeedPrefix, nil)
	pos := uint64(0)
	for iter.Next() {
		keyBytes := bytes.TrimPrefix(iter.Key(), schema.BlockMetadataInputFeedPrefix)
		if binary.BigEndian.Uint64(keyBytes) != blocksWithBlockMetadata[pos] {
			t.Fatalf("unexpected presence of blockMetadata, when blocks are synced via L1. msgSeqNum: %d, expectedMsgSeqNum: %d", binary.BigEndian.Uint64(keyBytes), blocksWithBlockMetadata[pos])
		}
		pos++
	}
	iter.Release()
	iter = consensusDB.NewIterator(schema.MissingBlockMetadataInputFeedPrefix, nil)
	pos = trackBlockMetadataFrom
	i := 0
	for iter.Next() {
		// Blocks with blockMetadata present shouldn't have the schema.MissingBlockMetadataInputFeedPrefix keys present in arbDB
		for i < len(blocksWithBlockMetadata) && blocksWithBlockMetadata[i] == pos {
			i++
			pos++
		}
		keyBytes := bytes.TrimPrefix(iter.Key(), schema.MissingBlockMetadataInputFeedPrefix)
		if binary.BigEndian.Uint64(keyBytes) != pos {
			t.Fatalf("unexpected msgSeqNum with schema.MissingBlockMetadataInputFeedPrefix for blockMetadata. Want: %d, Got: %d", pos, binary.BigEndian.Uint64(keyBytes))
		}
		pos++
	}
	if pos-1 != latestL2 {
		t.Fatalf("number of keys with schema.MissingBlockMetadataInputFeedPrefix doesn't match expected value. Want: %d, Got: %d", latestL2, pos-1)
	}
	iter.Release()

	// Rebuild blockMetadata and cleanup trackers from ConsensusDB
	rebuildStartPos := uint64(5)
	blockMetadataFetcher, err := arbnode.NewBlockMetadataFetcher(ctx, arbnode.BlockMetadataFetcherConfig{Source: rpcclient.ClientConfig{URL: builder.L2.Stack.HTTPEndpoint()}}, consensusDB, builder.L2.ExecNode.ExecEngine.GetGenesisBlockNumber(), newNode.ExecNode, rebuildStartPos, builder.chainConfig.ChainID.Uint64())
	Require(t, err)
	Require(t, blockMetadataFetcher.InitializeTrackBlockMetadataFrom())
	blockMetadataFetcher.Update(ctx)

	// Check if all blockMetadata starting from rebuildStartPos was synced from bulk BlockMetadata API via the blockMetadataFetcher and that trackers for missing blockMetadata were cleared
	// Note that trackers for missing blockMetadata below rebuildStartPos won't be cleared and that is expected since we give user choice to only sync from a certain target instead of syncing
	// all the missing blockMetadata. Currently this target is set by node to the same value as TrackBlockMetadataFrom flag
	iter = consensusDB.NewIterator(schema.BlockMetadataInputFeedPrefix, nil)
	pos = rebuildStartPos
	for iter.Next() {
		keyBytes := bytes.TrimPrefix(iter.Key(), schema.BlockMetadataInputFeedPrefix)
		if binary.BigEndian.Uint64(keyBytes) != pos {
			t.Fatalf("unexpected msgSeqNum with schema.BlockMetadataInputFeedPrefix for blockMetadata. Want: %d, Got: %d", pos, binary.BigEndian.Uint64(keyBytes))
		}
		if !bytes.Equal(sampleBulkData[pos-1], iter.Value()) {
			t.Fatalf("blockMetadata mismatch for blockNumber: %d. Want: %v, Got: %v", pos, sampleBulkData[pos-1], iter.Value())
		}
		pos++
	}
	if pos-1 != latestL2 {
		t.Fatalf("number of keys with schema.BlockMetadataInputFeedPrefix doesn't match expected value. Want: %d, Got: %d", latestL2, pos-1)
	}
	iter.Release()
	iter = consensusDB.NewIterator(schema.MissingBlockMetadataInputFeedPrefix, nil)
	pos = trackBlockMetadataFrom
	for iter.Next() {
		keyBytes := bytes.TrimPrefix(iter.Key(), schema.MissingBlockMetadataInputFeedPrefix)
		if binary.BigEndian.Uint64(keyBytes) != pos {
			t.Fatalf("unexpected msgSeqNum with schema.MissingBlockMetadataInputFeedPrefix for blockMetadata. Want: %d, Got: %d", pos, binary.BigEndian.Uint64(keyBytes))
		}
		pos++
	}
	if pos != rebuildStartPos {
		t.Fatalf("number of keys with schema.MissingBlockMetadataInputFeedPrefix doesn't match expected value. Want: %d, Got: %d", rebuildStartPos-trackBlockMetadataFrom, pos-trackBlockMetadataFrom)
	}
	iter.Release()
}

func TestTimeboostBulkBlockMetadataAPI(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false).DontParalellise().WithDatabase(rawdb.DBPebble)
	builder.nodeConfig.TransactionStreamer.TrackBlockMetadataFrom = 1
	builder.execConfig.BlockMetadataApiCacheSize = 0 // Caching is disabled
	cleanup := builder.Build(t)
	defer cleanup()

	consensusDB := builder.L2.ConsensusNode.ConsensusDB

	// Clean BlockMetadata of the blocks Build produced, so that only the sample data below remains
	builtL2, err := builder.L2.Client.BlockNumber(ctx)
	Require(t, err)
	for i := uint64(1); i <= builtL2; i++ {
		Require(t, consensusDB.Delete(dbKey([]byte("t"), i)))
	}

	// Generate blocks until current block is end
	start := 1
	end := 20
	builder.L2Info.GenerateAccount("User")
	user := builder.L2Info.GetDefaultTransactOpts("User", ctx)
	for i := 0; ; i++ {
		builder.L2.TransferBalanceTo(t, "Owner", util.RemapL1Address(user.From), big.NewInt(1e18), builder.L2Info)
		latestL2, err := builder.L2.Client.BlockNumber(ctx)
		Require(t, err)
		// Clean BlockMetadata from consensusDB so that we can modify it at will
		Require(t, consensusDB.Delete(dbKey([]byte("t"), latestL2)))
		// #nosec G115
		if latestL2 > uint64(end)+10 {
			break
		}
	}
	var sampleBulkData []gethexec.NumberAndBlockMetadata
	for i := start; i <= end; i += 2 {
		sampleData := gethexec.NumberAndBlockMetadata{
			// #nosec G115
			BlockNumber: uint64(i),
			// #nosec G115
			RawMetadata: []byte{0, uint8(i)},
		}
		sampleBulkData = append(sampleBulkData, sampleData)
		Require(t, consensusDB.Put(dbKey([]byte("t"), sampleData.BlockNumber), sampleData.RawMetadata))
	}

	l2rpc := builder.L2.Stack.Attach()
	var result []gethexec.NumberAndBlockMetadata
	err = l2rpc.CallContext(ctx, &result, "arb_getRawBlockMetadata", rpc.BlockNumber(start), "latest") // Test rpc.BlockNumber feature, send "latest" as an arg instead of blockNumber
	Require(t, err)

	if len(result) != len(sampleBulkData) {
		t.Fatalf("number of entries in arb_getRawBlockMetadata is incorrect. Got: %d, Want: %d", len(result), len(sampleBulkData))
	}
	for i, data := range result {
		if data.BlockNumber != sampleBulkData[i].BlockNumber {
			t.Fatalf("BlockNumber mismatch. Got: %d, Want: %d", data.BlockNumber, sampleBulkData[i].BlockNumber)
		}
		if !bytes.Equal(data.RawMetadata, sampleBulkData[i].RawMetadata) {
			t.Fatalf("RawMetadata. Got: %s, Want: %s", data.RawMetadata, sampleBulkData[i].RawMetadata)
		}
	}

	// Test that without cache the result returned is always in sync with ConsensusDB
	sampleBulkData[0].RawMetadata = []byte{1, 11}
	Require(t, consensusDB.Put(dbKey([]byte("t"), 1), sampleBulkData[0].RawMetadata))

	err = l2rpc.CallContext(ctx, &result, "arb_getRawBlockMetadata", rpc.BlockNumber(1), rpc.BlockNumber(1))
	Require(t, err)
	if len(result) != 1 {
		t.Fatal("result returned with more than one entry")
	}
	if !bytes.Equal(sampleBulkData[0].RawMetadata, result[0].RawMetadata) {
		t.Fatal("BlockMetadata gotten from API doesn't match the latest entry in ConsensusDB")
	}

	// Test that LRU caching works
	builder.execConfig.BlockMetadataApiCacheSize = 1000
	builder.execConfig.BlockMetadataApiBlocksLimit = 25
	builder.RestartL2Node(t)
	l2rpc = builder.L2.Stack.Attach()
	err = l2rpc.CallContext(ctx, &result, "arb_getRawBlockMetadata", rpc.BlockNumber(start), rpc.BlockNumber(end))
	Require(t, err)

	consensusDB = builder.L2.ConsensusNode.ConsensusDB
	updatedBlockMetadata := []byte{2, 12}
	Require(t, consensusDB.Put(dbKey([]byte("t"), 1), updatedBlockMetadata))

	err = l2rpc.CallContext(ctx, &result, "arb_getRawBlockMetadata", rpc.BlockNumber(1), rpc.BlockNumber(1))
	Require(t, err)
	if len(result) != 1 {
		t.Fatal("result returned with more than one entry")
	}
	if bytes.Equal(updatedBlockMetadata, result[0].RawMetadata) {
		t.Fatal("BlockMetadata should've been fetched from cache and not the db")
	}
	if !bytes.Equal(sampleBulkData[0].RawMetadata, result[0].RawMetadata) {
		t.Fatal("incorrect caching of BlockMetadata")
	}

	// Test that ErrBlockMetadataApiBlocksLimitExceeded is thrown when query range exceeds the limit
	err = l2rpc.CallContext(ctx, &result, "arb_getRawBlockMetadata", rpc.BlockNumber(start), rpc.BlockNumber(26))
	if !strings.Contains(err.Error(), gethexec.ErrBlockMetadataApiBlocksLimitExceeded.Error()) {
		t.Fatalf("expecting ErrBlockMetadataApiBlocksLimitExceeded error, got: %v", err)
	}

	// A Reorg event should clear the cache, hence the data fetched now should be accurate
	Require(t, builder.L2.ConsensusNode.TxStreamer.ReorgAt(10))
	// Give time for BulkBlockMetadataFetcher to receive the reorg event and clear its cache
	var succeeded bool
	for range 10 {
		err = l2rpc.CallContext(ctx, &result, "arb_getRawBlockMetadata", rpc.BlockNumber(start), rpc.BlockNumber(end))
		Require(t, err)
		if bytes.Equal(updatedBlockMetadata, result[0].RawMetadata) {
			succeeded = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !succeeded {
		t.Fatal("BlockMetadata should've been fetched from db and not the cache")
	}
}
