// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package anytrust

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/headerreader"
)

func TestResolveFinalizedBlockNr(t *testing.T) {
	notSupported := fmt.Errorf("%w: finalized block not found", headerreader.ErrBlockNumberNotSupported)
	otherErr := errors.New("failed to get latest finalized block")
	for _, tc := range []struct {
		name      string
		head      uint64
		finalized uint64
		err       error
		want      uint64
		wantErr   error
	}{
		{name: "finalized block", head: 1000, finalized: 930, want: 930},
		{name: "finalized block above head", head: 1000, finalized: 1001, want: 1000},
		{name: "unsupported", head: 1000, err: notSupported, want: 988},
		{name: "unsupported with head at fallback distance", head: 12, err: notSupported, want: 0},
		{name: "unsupported with head below fallback distance", head: 5, err: notSupported, want: 0},
		{name: "other error", head: 1000, err: otherErr, wantErr: otherErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveFinalizedBlockNr(tc.head, tc.finalized, tc.err)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestNextLowBlockNr(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		low, scanFrom, scanTo, finalized uint64
		want                             uint64
	}{
		{name: "finalized inside scanned range", low: 100, scanFrom: 100, scanTo: 200, finalized: 150, want: 151},
		{name: "finalized above scanned range", low: 100, scanFrom: 100, scanTo: 200, finalized: 900, want: 201},
		{name: "finalized below low block", low: 100, scanFrom: 100, scanTo: 200, finalized: 40, want: 100},
		{name: "later read of a pass", low: 100, scanFrom: 201, scanTo: 300, finalized: 250, want: 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, nextLowBlockNr(tc.low, tc.scanFrom, tc.scanTo, tc.finalized))
		})
	}
}

// fakeParentChain serves the eth RPC methods that l1SyncService uses.
type fakeParentChain struct {
	head         uint64
	finalized    uint64
	finalizedErr error
	batches      []types.Log

	scannedTo   uint64
	dataQueries int
}

type fakeLogQuery struct {
	BlockHash *common.Hash    `json:"blockHash"`
	FromBlock *hexutil.Uint64 `json:"fromBlock"`
	ToBlock   *hexutil.Uint64 `json:"toBlock"`
}

func (c *fakeParentChain) GetBlockByNumber(number rpc.BlockNumber, _ bool) (*types.Header, error) {
	blockNr := c.head
	if number == rpc.FinalizedBlockNumber {
		if c.finalizedErr != nil {
			return nil, c.finalizedErr
		}
		blockNr = c.finalized
	}
	return &types.Header{Number: new(big.Int).SetUint64(blockNr), Difficulty: common.Big0}, nil
}

// Call answers batchCount with a value that never matches the last synced batch.
func (c *fakeParentChain) Call(_ map[string]any, _ rpc.BlockNumberOrHash) hexutil.Bytes {
	return common.BigToHash(big.NewInt(math.MaxInt64)).Bytes()
}

func (c *fakeParentChain) GetLogs(query fakeLogQuery) ([]types.Log, error) {
	if query.BlockHash != nil {
		c.dataQueries++
		data, err := sequencerBatchDataABI.Inputs.NonIndexed().Pack([]byte{0})
		if err != nil {
			return nil, err
		}
		return []types.Log{{Topics: []common.Hash{sequencerBatchDataABI.ID, {}}, Data: data}}, nil
	}
	from, to := uint64(*query.FromBlock), uint64(*query.ToBlock)
	if from > to {
		return nil, errors.New("invalid block range params")
	}
	c.scannedTo = arbmath.MaxInt(c.scannedTo, to)
	logs := []types.Log{}
	for _, batch := range c.batches {
		if batch.BlockNumber >= from && batch.BlockNumber <= to {
			logs = append(logs, batch)
		}
	}
	return logs, nil
}

func batchDeliveredLog(t *testing.T, blockNr uint64, afterAcc common.Hash) types.Log {
	t.Helper()
	event := sequencerInboxABI.Events[sequencerBatchDeliveredEvent]
	data, err := event.Inputs.NonIndexed().Pack(
		[32]byte{}, common.Big0, bridgegen.IBridgeTimeBounds{}, uint8(batchDataSeparateEvent))
	require.NoError(t, err)
	return types.Log{
		Topics:      []common.Hash{BatchDeliveredID, common.BigToHash(common.Big1), {}, afterAcc},
		Data:        data,
		BlockNumber: blockNr,
	}
}

func newTestSyncService(t *testing.T, chain *fakeParentChain, useFinalityData bool) *l1SyncService {
	t.Helper()
	server := rpc.NewServer()
	t.Cleanup(server.Stop)
	require.NoError(t, server.RegisterName("eth", chain))
	client := ethclient.NewClient(rpc.DialInProc(server))
	t.Cleanup(client.Close)

	readerConfig := headerreader.TestConfig
	readerConfig.UseFinalityData = useFinalityData
	reader, err := headerreader.New(t.Context(), client, func() *headerreader.Config { return &readerConfig }, nil)
	require.NoError(t, err)

	syncConfig := DefaultSyncToStorageConfig
	syncConfig.StateDir = t.TempDir()
	storage := NewMemoryBackedStorageService(t.Context())
	service, err := newl1SyncService(&syncConfig, storage, storage, reader, common.Address{})
	require.NoError(t, err)
	return service
}

func syncToHead(t *testing.T, ctx context.Context, service *l1SyncService) {
	t.Helper()
	for range 100 {
		require.NoError(t, service.readMore(ctx))
		if !service.catchingUp {
			return
		}
	}
	t.Fatal("sync did not reach the parent chain head")
}

func TestSyncLowBlockFollowsFinalizedBlock(t *testing.T) {
	chain := &fakeParentChain{head: 200, finalized: 130}
	service := newTestSyncService(t, chain, true)

	syncToHead(t, t.Context(), service)
	require.Equal(t, uint64(200), chain.scannedTo)
	require.Equal(t, uint64(131), service.lowBlockNr)
	require.Equal(t, uint64(131), readSyncStateOrDefault(service.config.StateDir, 0))

	chain.head, chain.finalized = 201, 90
	syncToHead(t, t.Context(), service)
	require.Equal(t, uint64(131), service.lowBlockNr)

	chain.head, chain.finalizedErr = 202, errors.New("unavailable")
	require.Error(t, service.readMore(t.Context()))
	require.Equal(t, uint64(131), service.lowBlockNr)
	require.Equal(t, uint64(201), chain.scannedTo)
}

func TestSyncWithoutFinalityDataBelowFallbackDistance(t *testing.T) {
	chain := &fakeParentChain{head: 5}
	service := newTestSyncService(t, chain, false)

	syncToHead(t, t.Context(), service)
	require.Equal(t, uint64(5), chain.scannedTo)
	require.Equal(t, uint64(1), service.lowBlockNr)
}

func TestSyncReachesHeadWhenUnfinalizedRangeExceedsOneRead(t *testing.T) {
	chain := &fakeParentChain{head: 1000, finalized: 10}
	service := newTestSyncService(t, chain, true)

	syncToHead(t, t.Context(), service)
	require.Equal(t, uint64(1000), chain.scannedTo)
	require.Equal(t, uint64(11), service.lowBlockNr)
}

func TestSyncWhenHeadIsFinalized(t *testing.T) {
	chain := &fakeParentChain{head: 50, finalized: 50}
	service := newTestSyncService(t, chain, true)

	syncToHead(t, t.Context(), service)
	require.Equal(t, uint64(51), service.lowBlockNr)
	syncToHead(t, t.Context(), service)
	require.Equal(t, uint64(51), service.lowBlockNr)
}

func TestSyncSkipsHandledBatchesUntilReorg(t *testing.T) {
	chain := &fakeParentChain{head: 100, finalized: 30}
	chain.batches = []types.Log{batchDeliveredLog(t, 80, common.Hash{1})}
	service := newTestSyncService(t, chain, true)

	syncToHead(t, t.Context(), service)
	chain.head = 101
	syncToHead(t, t.Context(), service)
	require.Equal(t, 1, chain.dataQueries)

	// A reorg replaces the batch with another one that has the same sequence number.
	chain.head = 102
	chain.batches = []types.Log{batchDeliveredLog(t, 60, common.Hash{2})}
	syncToHead(t, t.Context(), service)
	require.Equal(t, 2, chain.dataQueries)

	chain.head, chain.finalized = 160, 90
	syncToHead(t, t.Context(), service)
	require.Equal(t, 2, chain.dataQueries)
	require.Empty(t, service.handledBatches)
}
