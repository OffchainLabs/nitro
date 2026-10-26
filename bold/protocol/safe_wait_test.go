// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package protocol

import (
	"context"
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

func TestSafeWaitInterval(t *testing.T) {
	for _, tc := range []struct {
		name             string
		txTime, safeTime uint64
		want             time.Duration
	}{
		{"same timestamp", 100, 100, minSafeWaitInterval},
		{"safe newer than tx", 100, 105, minSafeWaitInterval},
		{"small gap", 105, 100, 5 * time.Second},
		{"large gap", 3700, 100, maxSafeWaitInterval},
		{"max gap", math.MaxUint64, 0, maxSafeWaitInterval},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, safeWaitInterval(tc.txTime, tc.safeTime))
		})
	}
}

// fakeSafeBackend has one block per second (block time == block number). Safe heads and receipts
// are returned in order per query, repeating the last one; a nil receipt means not found.
type fakeSafeBackend struct {
	ChainBackend
	safeHeads       []uint64
	receipts        []*types.Receipt
	safeQueries     int
	receiptQueries  int
	txHeaderFetches int
	headerErr       error
}

func (b *fakeSafeBackend) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	if b.headerErr != nil {
		return nil, b.headerErr
	}
	if number.Sign() < 0 {
		head := b.safeHeads[min(b.safeQueries, len(b.safeHeads)-1)]
		b.safeQueries++
		return &types.Header{Number: new(big.Int).SetUint64(head), Time: head}, nil
	}
	b.txHeaderFetches++
	return &types.Header{Number: new(big.Int).Set(number), Time: number.Uint64()}, nil
}

func (b *fakeSafeBackend) TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error) {
	receipt := b.receipts[min(b.receiptQueries, len(b.receipts)-1)]
	b.receiptQueries++
	if receipt == nil {
		return nil, ethereum.NotFound
	}
	return receipt, nil
}

func TestWaitForTxToBeSafe(t *testing.T) {
	txHash := common.HexToHash("0x1")
	receiptAt := func(block uint64) *types.Receipt {
		return &types.Receipt{TxHash: txHash, BlockNumber: new(big.Int).SetUint64(block)}
	}

	t.Run("already safe", func(t *testing.T) {
		receipt := receiptAt(10)
		backend := &fakeSafeBackend{safeHeads: []uint64{12}, receipts: []*types.Receipt{receipt}}
		got, err := WaitForTxToBeSafe(t.Context(), backend, txHash, rpc.SafeBlockNumber)
		require.NoError(t, err)
		require.Same(t, receipt, got)
		require.Equal(t, 1, backend.safeQueries)
		require.Zero(t, backend.txHeaderFetches)
	})

	t.Run("waits for timestamp gap", func(t *testing.T) {
		receipt := receiptAt(10)
		backend := &fakeSafeBackend{safeHeads: []uint64{8, 10}, receipts: []*types.Receipt{receipt}}
		start := time.Now()
		got, err := WaitForTxToBeSafe(t.Context(), backend, txHash, rpc.SafeBlockNumber)
		require.NoError(t, err)
		require.GreaterOrEqual(t, time.Since(start), 2*time.Second)
		require.Same(t, receipt, got)
		require.Equal(t, 2, backend.safeQueries)
		require.Equal(t, 1, backend.txHeaderFetches)
	})

	t.Run("follows tx reorged past the safe head", func(t *testing.T) {
		// Safe reaches the tx's original block 10 only after the tx moved to block 12.
		reorged := receiptAt(12)
		backend := &fakeSafeBackend{safeHeads: []uint64{9, 11, 12}, receipts: []*types.Receipt{receiptAt(10), reorged}}
		got, err := WaitForTxToBeSafe(t.Context(), backend, txHash, rpc.SafeBlockNumber)
		require.NoError(t, err)
		require.Same(t, reorged, got)
		require.Equal(t, 3, backend.safeQueries)
		require.Equal(t, 2, backend.txHeaderFetches)
	})

	t.Run("waits for receipt of tx reorged out", func(t *testing.T) {
		receipt := receiptAt(10)
		backend := &fakeSafeBackend{safeHeads: []uint64{12}, receipts: []*types.Receipt{nil, receipt}}
		got, err := WaitForTxToBeSafe(t.Context(), backend, txHash, rpc.SafeBlockNumber)
		require.NoError(t, err)
		require.Same(t, receipt, got)
		require.Equal(t, 2, backend.receiptQueries)
	})

	t.Run("retries header errors until context ends", func(t *testing.T) {
		backend := &fakeSafeBackend{headerErr: errors.New("rpc unavailable"), receipts: []*types.Receipt{receiptAt(10)}}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := WaitForTxToBeSafe(ctx, backend, txHash, rpc.SafeBlockNumber)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("context deadline", func(t *testing.T) {
		backend := &fakeSafeBackend{safeHeads: []uint64{9}, receipts: []*types.Receipt{receiptAt(10)}}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := WaitForTxToBeSafe(ctx, backend, txHash, rpc.SafeBlockNumber)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}
