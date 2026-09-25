// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/arbitrum/multigas"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbos/l1pricing"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/precompiles"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
)

func TestManageTransactionFilterers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).
		DefaultConfig(t, true).
		WithArbOSVersion(params.ArbosVersion_TransactionFiltering)

	cleanup := builder.Build(t)
	defer cleanup()

	ownerTxOpts := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)

	builder.L2Info.GenerateAccount("User")
	builder.L2Info.GenerateAccount("User2") // For time warp
	builder.L2.TransferBalance(t, "Owner", "User", big.NewInt(1e16), builder.L2Info)
	userTxOpts := builder.L2Info.GetDefaultTransactOpts("User", ctx)

	ownerCallOpts := &bind.CallOpts{Context: ctx, From: ownerTxOpts.From}
	userCallOpts := &bind.CallOpts{Context: ctx, From: userTxOpts.From}

	txHash := common.BytesToHash([]byte{1, 2, 3, 4, 5})

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	require.NoError(t, err)

	arbOwnerABI, err := precompilesgen.ArbOwnerMetaData.GetAbi()
	Require(t, err)
	filtererAddedTopic := arbOwnerABI.Events["TransactionFiltererAdded"].ID
	filtererDeletedTopic := arbOwnerABI.Events["TransactionFiltererRemoved"].ID

	filteredTransactionsManagerABI, err := precompilesgen.ArbFilteredTransactionsManagerMetaData.GetAbi()
	Require(t, err)
	txAddedTopic := filteredTransactionsManagerABI.Events["FilteredTransactionAdded"].ID
	txDeletedTopic := filteredTransactionsManagerABI.Events["FilteredTransactionDeleted"].ID

	arbFilteredTxs, err := precompilesgen.NewArbFilteredTransactionsManager(
		types.ArbFilteredTransactionsManagerAddress,
		builder.L2.Client,
	)
	require.NoError(t, err)

	// Adding a filterer should be disabled by default by ArbFiltereredTransactionManagerFromTime
	_, err = arbOwner.AddTransactionFilterer(&ownerTxOpts, userTxOpts.From)
	require.Error(t, err)

	// Make sure transaction filtering can not be enabled before one week delay
	hdr, err := builder.L2.Client.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	tryEnableAt := hdr.Time + (5 * 24 * 60 * 60) // 5 days in the future
	_, err = arbOwner.SetTransactionFilteringFrom(&ownerTxOpts, tryEnableAt)
	require.Error(t, err)

	// Re-fetch header to minimize drift between the timestamp we read and the
	// block timestamp at which the next tx actually executes.
	hdr, err = builder.L2.Client.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	// Add a 120-second buffer to account for drift between the header
	// timestamp we read and the block timestamp at which the enable tx
	// actually executes in CI.
	const enableBuffer uint64 = 120
	enableAt := hdr.Time + precompiles.FeatureEnableDelay + enableBuffer
	tx, err := arbOwner.SetTransactionFilteringFrom(&ownerTxOpts, enableAt)
	require.NoError(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)

	warpL1Time(t, builder, ctx, hdr.Time, precompiles.FeatureEnableDelay+enableBuffer+1)

	// Initially neither owner nor user can modify filtered transactions,
	// but both can read (get) filtered status
	isFiltered, err := arbFilteredTxs.IsTransactionFiltered(ownerCallOpts, txHash)
	require.NoError(t, err)
	require.False(t, isFiltered)
	_, err = arbFilteredTxs.AddFilteredTransaction(&ownerTxOpts, txHash)
	require.Error(t, err)

	_, err = arbFilteredTxs.IsTransactionFiltered(userCallOpts, txHash)
	require.NoError(t, err)
	_, err = arbFilteredTxs.AddFilteredTransaction(&userTxOpts, txHash)
	require.Error(t, err)

	// Owner grants user transaction filterer role
	tx, err = arbOwner.AddTransactionFilterer(&ownerTxOpts, userTxOpts.From)
	require.NoError(t, err)
	receipt, err := builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)

	// Check that the TransactionFiltererAdded event was emitted
	foundAdded := false
	for _, lg := range receipt.Logs {
		if lg.Topics[0] != filtererAddedTopic {
			continue
		}
		ev, err := arbOwner.ParseTransactionFiltererAdded(*lg)
		require.NoError(t, err)
		require.Equal(t, userTxOpts.From, ev.Filterer)
		foundAdded = true
		break
	}
	require.True(t, foundAdded)

	isFilterer, err := arbOwner.IsTransactionFilterer(ownerCallOpts, userTxOpts.From)
	require.NoError(t, err)
	require.True(t, isFilterer)

	// Owner is still not a filterer, so owner still cannot call the manager
	_, err = arbFilteredTxs.AddFilteredTransaction(&ownerTxOpts, txHash)
	require.Error(t, err)

	// User can call the manager and the tx is initially not filtered
	filtered, err := arbFilteredTxs.IsTransactionFiltered(userCallOpts, txHash)
	require.NoError(t, err)
	require.False(t, filtered)

	// User filters the tx
	tx, err = arbFilteredTxs.AddFilteredTransaction(&userTxOpts, txHash)
	require.NoError(t, err)
	receipt, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)

	// Check that the FilteredTransactionAdded event was emitted
	foundAdded = false
	for _, lg := range receipt.Logs {
		if lg.Topics[0] != txAddedTopic {
			continue
		}
		ev, err := arbFilteredTxs.ParseFilteredTransactionAdded(*lg)
		require.NoError(t, err)
		require.Equal(t, txHash, common.BytesToHash(ev.TxHash[:]))
		foundAdded = true
		break
	}
	require.True(t, foundAdded)

	filtered, err = arbFilteredTxs.IsTransactionFiltered(userCallOpts, txHash)
	require.NoError(t, err)
	require.True(t, filtered)

	// User unfilters the tx
	tx, err = arbFilteredTxs.DeleteFilteredTransaction(&userTxOpts, txHash)
	require.NoError(t, err)
	receipt, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)

	// Check that the FilteredTransactionDeleted event was emitted
	foundDeleted := false
	for _, lg := range receipt.Logs {
		if lg.Topics[0] != txDeletedTopic {
			continue
		}
		ev, err := arbFilteredTxs.ParseFilteredTransactionDeleted(*lg)
		require.NoError(t, err)
		require.Equal(t, txHash, common.BytesToHash(ev.TxHash[:]))
		foundDeleted = true
		break
	}
	require.True(t, foundDeleted)

	filtered, err = arbFilteredTxs.IsTransactionFiltered(userCallOpts, txHash)
	require.NoError(t, err)
	require.False(t, filtered)

	// Owner revokes the role
	tx, err = arbOwner.RemoveTransactionFilterer(&ownerTxOpts, userTxOpts.From)
	require.NoError(t, err)
	receipt, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)

	// Check that the TransactionFiltererRemoved event was emitted
	foundDeleted = false
	for _, lg := range receipt.Logs {
		if lg.Topics[0] != filtererDeletedTopic {
			continue
		}
		ev, err := arbOwner.ParseTransactionFiltererRemoved(*lg)
		require.NoError(t, err)
		require.Equal(t, userTxOpts.From, ev.Filterer)
		foundDeleted = true
		break
	}
	require.True(t, foundDeleted)

	isFilterer, err = arbOwner.IsTransactionFilterer(ownerCallOpts, userTxOpts.From)
	require.NoError(t, err)
	require.False(t, isFilterer)

	// User is no longer authorised
	_, err = arbFilteredTxs.DeleteFilteredTransaction(&userTxOpts, txHash)
	require.Error(t, err)

	// Disable transaction filtering feature again
	tx, err = arbOwner.SetTransactionFilteringFrom(&ownerTxOpts, 0)
	require.NoError(t, err)
	receipt, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)
}

func TestFilteredTransactionsManagerFreeOps(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	arbOSInit := &params.ArbOSInit{
		TransactionFilteringEnabled: true,
	}

	builder := NewNodeBuilder(ctx).
		DefaultConfig(t, true).
		WithArbOSVersion(params.ArbosVersion_TransactionFiltering).
		WithArbOSInit(arbOSInit)

	cleanup := builder.Build(t)
	defer cleanup()

	ownerTxOpts := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	ownerTxOpts.GasLimit = 32000000

	filtererName := "Filterer"
	builder.L2Info.GenerateAccount(filtererName)
	builder.L2.TransferBalance(t, "Owner", filtererName, big.NewInt(1e16), builder.L2Info)

	filtererTxOpts := builder.L2Info.GetDefaultTransactOpts(filtererName, ctx)
	filtererTxOpts.GasLimit = 32000000

	txHash := common.BytesToHash([]byte{1, 2, 3, 4, 5})

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	require.NoError(t, err)

	arbFilteredTxs, err := precompilesgen.NewArbFilteredTransactionsManager(
		types.ArbFilteredTransactionsManagerAddress,
		builder.L2.Client,
	)
	require.NoError(t, err)

	// Non-filterer call should fail
	_, err = arbFilteredTxs.AddFilteredTransaction(&ownerTxOpts, txHash)
	require.Error(t, err)

	// Owner grants filterer role
	tx, err := arbOwner.AddTransactionFilterer(&ownerTxOpts, filtererTxOpts.From)
	require.NoError(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)

	// Filterer acts (should be free for StorageAccess)
	tx, err = arbFilteredTxs.AddFilteredTransaction(&filtererTxOpts, txHash)
	require.NoError(t, err)
	receipt, err := builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)
	require.Equal(t, uint64(0), receipt.MultiGasUsed.Get(multigas.ResourceKindStorageAccessWrite))

	tx, err = arbFilteredTxs.DeleteFilteredTransaction(&filtererTxOpts, txHash)
	require.NoError(t, err)
	receipt, err = builder.L2.EnsureTxSucceeded(tx)
	require.NoError(t, err)
	require.Equal(t, uint64(0), receipt.MultiGasUsed.Get(multigas.ResourceKindStorageAccessWrite))
}

func warpL1Time(t *testing.T, builder *NodeBuilder, ctx context.Context, currentL1time, advanceTime uint64) uint64 {
	t.Log("Warping L1 time...")
	l1LatestHeader, err := builder.L1.Client.HeaderByNumber(ctx, big.NewInt(int64(rpc.LatestBlockNumber)))
	Require(t, err)
	if currentL1time == 0 {
		currentL1time = l1LatestHeader.Time
	}
	newL1Timestamp := currentL1time + advanceTime
	timeWarpHeader := &arbostypes.L1IncomingMessageHeader{
		Kind:        arbostypes.L1MessageType_L2Message,
		Poster:      l1pricing.BatchPosterAddress,
		BlockNumber: l1LatestHeader.Number.Uint64(),
		Timestamp:   newL1Timestamp,
		RequestId:   nil,
		L1BaseFee:   nil,
	}
	tx := builder.L2Info.PrepareTx("Faucet", "User2", 300000, big.NewInt(1), nil)
	hooks := gethexec.MakeZeroTxSizeSequencingHooksForTesting(types.Transactions{tx}, nil, nil)
	sequenceTransactions(t, builder, timeWarpHeader, hooks)
	return newL1Timestamp
}
