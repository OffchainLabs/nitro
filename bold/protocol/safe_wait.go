// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package protocol

import (
	"context"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/bold/retry"
	"github.com/offchainlabs/nitro/util/arbmath"
)

const (
	minSafeWaitInterval = time.Second
	maxSafeWaitInterval = 30 * time.Second
)

// WaitForTxToBeSafe waits until the block containing the tx is at or behind the blockTag head
// and returns the tx's receipt.
func WaitForTxToBeSafe(
	ctx context.Context,
	backend ChainBackend,
	txHash common.Hash,
	blockTag rpc.BlockNumber,
) (*types.Receipt, error) {
	var txHeader *types.Header
	for {
		safeHeader, err := retry.UntilSucceeds(ctx, func() (*types.Header, error) {
			return backend.HeaderByNumber(ctx, big.NewInt(int64(blockTag)))
		}, retry.WithInterval(minSafeWaitInterval))
		if err != nil {
			return nil, err
		}
		// Read after the safe head, so a receipt at or below it is in the safe chain even if the tx was reorged.
		receipt, err := bind.WaitMinedHash(ctx, backend, txHash)
		if err != nil {
			return nil, err
		}
		if safeHeader.Number.Cmp(receipt.BlockNumber) >= 0 {
			return receipt, nil
		}
		if txHeader == nil || txHeader.Number.Cmp(receipt.BlockNumber) != 0 {
			txHeader, err = retry.UntilSucceeds(ctx, func() (*types.Header, error) {
				return backend.HeaderByNumber(ctx, receipt.BlockNumber)
			}, retry.WithInterval(minSafeWaitInterval))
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
}

// safeWaitInterval estimates how long the safe head needs to reach the tx's block from their
// timestamp gap, bounded so the safe head is re-checked regularly.
func safeWaitInterval(txBlockTime, safeBlockTime uint64) time.Duration {
	gapSeconds := min(arbmath.SaturatingUSub(txBlockTime, safeBlockTime), uint64(maxSafeWaitInterval/time.Second))
	return max(arbmath.SaturatingCast[time.Duration](gapSeconds)*time.Second, minSafeWaitInterval)
}
