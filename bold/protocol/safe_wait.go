// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package protocol

import (
	"context"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/bold/retry"
	"github.com/offchainlabs/nitro/util/arbmath"
)

const (
	minSafeWaitInterval = time.Second
	maxSafeWaitInterval = 30 * time.Second
)

// WaitForTxToBeSafe waits until the block containing tx is at or behind the blockTag head,
// following the tx if it gets reorged into a different block, and returns its latest receipt.
func WaitForTxToBeSafe(
	ctx context.Context,
	backend ChainBackend,
	tx *types.Transaction,
	receipt *types.Receipt,
	blockTag rpc.BlockNumber,
) (*types.Receipt, error) {
	var txHeader *types.Header
	for {
		safeHeader, err := retry.UntilSucceeds(ctx, func() (*types.Header, error) {
			return backend.HeaderByNumber(ctx, big.NewInt(int64(blockTag)))
		})
		if err != nil {
			return nil, err
		}
		if safeHeader.Number.Cmp(receipt.BlockNumber) >= 0 {
			break
		}
		if txHeader == nil {
			txHeader, err = retry.UntilSucceeds(ctx, func() (*types.Header, error) {
				return backend.HeaderByNumber(ctx, receipt.BlockNumber)
			})
			if err != nil {
				return nil, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(safeWaitInterval(txHeader.Time, safeHeader.Time)):
		}
	}

	// The tx may have been reorged into a different block while we waited.
	receiptLatest, err := bind.WaitMined(ctx, backend, tx)
	if err != nil {
		return nil, err
	}
	if receiptLatest.BlockNumber.Cmp(receipt.BlockNumber) != 0 {
		return WaitForTxToBeSafe(ctx, backend, tx, receiptLatest, blockTag)
	}
	return receiptLatest, nil
}

// safeWaitInterval estimates how long the safe head needs to reach the tx's block from their
// timestamp gap, bounded so the safe head is re-checked regularly.
func safeWaitInterval(txBlockTime, safeBlockTime uint64) time.Duration {
	gapSeconds := min(arbmath.SaturatingUSub(txBlockTime, safeBlockTime), uint64(maxSafeWaitInterval/time.Second))
	return max(arbmath.SaturatingCast[time.Duration](gapSeconds)*time.Second, minSafeWaitInterval)
}
