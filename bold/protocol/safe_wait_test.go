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

// fakeSafeBackend has one block per second (block time == block number).
type fakeSafeBackend struct {
	ChainBackend
	safeHeads       []uint64 // safe head returned per query; the last one repeats
	safeQueries     int
	txHeaderFetches int
	latestReceipt   *types.Receipt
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
	return b.latestReceipt, nil
}

func TestWaitForTxToBeSafe(t *testing.T) {
	tx := types.NewTx(&types.LegacyTx{})
	receiptAt := func(block uint64) *types.Receipt {
		return &types.Receipt{TxHash: tx.Hash(), BlockNumber: new(big.Int).SetUint64(block)}
	}

	t.Run("already safe", func(t *testing.T) {
		backend := &fakeSafeBackend{safeHeads: []uint64{12}, latestReceipt: receiptAt(10)}
		got, err := WaitForTxToBeSafe(t.Context(), backend, tx, receiptAt(10), rpc.SafeBlockNumber)
		require.NoError(t, err)
		require.Equal(t, uint64(10), got.BlockNumber.Uint64())
		require.Equal(t, 1, backend.safeQueries)
		require.Zero(t, backend.txHeaderFetches)
	})

	t.Run("waits for timestamp gap", func(t *testing.T) {
		backend := &fakeSafeBackend{safeHeads: []uint64{8, 10}, latestReceipt: receiptAt(10)}
		start := time.Now()
		got, err := WaitForTxToBeSafe(t.Context(), backend, tx, receiptAt(10), rpc.SafeBlockNumber)
		require.NoError(t, err)
		require.GreaterOrEqual(t, time.Since(start), 2*time.Second)
		require.Equal(t, uint64(10), got.BlockNumber.Uint64())
		require.Equal(t, 2, backend.safeQueries)
		require.Equal(t, 1, backend.txHeaderFetches)
	})

	t.Run("follows reorged tx", func(t *testing.T) {
		backend := &fakeSafeBackend{safeHeads: []uint64{10, 10, 11}, latestReceipt: receiptAt(11)}
		got, err := WaitForTxToBeSafe(t.Context(), backend, tx, receiptAt(10), rpc.SafeBlockNumber)
		require.NoError(t, err)
		require.Equal(t, uint64(11), got.BlockNumber.Uint64())
		require.Equal(t, 3, backend.safeQueries)
	})

	t.Run("returns latest receipt after same-height reorg", func(t *testing.T) {
		reorged := receiptAt(10)
		reorged.BlockHash = common.HexToHash("0x1")
		backend := &fakeSafeBackend{safeHeads: []uint64{12}, latestReceipt: reorged}
		got, err := WaitForTxToBeSafe(t.Context(), backend, tx, receiptAt(10), rpc.SafeBlockNumber)
		require.NoError(t, err)
		require.Same(t, reorged, got)
	})

	t.Run("retries header errors until context ends", func(t *testing.T) {
		backend := &fakeSafeBackend{headerErr: errors.New("rpc unavailable"), latestReceipt: receiptAt(10)}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := WaitForTxToBeSafe(ctx, backend, tx, receiptAt(10), rpc.SafeBlockNumber)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("context deadline", func(t *testing.T) {
		backend := &fakeSafeBackend{safeHeads: []uint64{9}, latestReceipt: receiptAt(10)}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := WaitForTxToBeSafe(ctx, backend, tx, receiptAt(10), rpc.SafeBlockNumber)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}
