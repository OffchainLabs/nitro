// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package rpc

import (
	"context"
	"fmt"
	"math/big"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

const (
	recentBlockProbers = 32
	recentBlockLimit   = 300
	recentBlockTimeout = 5 * time.Second
)

// probeRecentBlocks calls probe on each block below recentBlockLimit once the block is written,
// before it is canonical, while Owner keeps sending User2 transfers. probe returns false to be
// retried, and a block still refused after recentBlockTimeout fails the scenario.
func probeRecentBlocks(env *systest.Env, probe func(ctx context.Context, blockHash common.Hash) (bool, error)) {
	if !env.L2.Info.HasAccount("User2") {
		env.L2.Info.GenerateAccount("User2")
	}
	db := env.L2.ExecNode.Backend.ChainDb()
	var next atomic.Uint64
	next.Store(1)
	g := env.Group()
	g.Go(func(ctx context.Context) error {
		for next.Load() < recentBlockLimit && ctx.Err() == nil {
			tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, new(big.Int).Lsh(big.NewInt(1), 128), nil)
			if err := env.L2.Client.SendTransaction(ctx, tx); err != nil {
				return err
			}
			receipt, err := env.L2.WaitForTx(tx, systest.DefaultTxWaitTimeout)
			if err != nil {
				return err
			}
			if receipt.Status != types.ReceiptStatusSuccessful {
				return fmt.Errorf("transfer %s failed", tx.Hash())
			}
		}
		return nil
	})

	for range recentBlockProbers {
		g.Go(func(ctx context.Context) error {
			for number := next.Load(); number < recentBlockLimit && ctx.Err() == nil; number = next.Load() {
				// core.BlockChain.writeBlockWithState stores the header before it references the block's state.
				// writeHeadBlock makes the block canonical only afterward, and the probes race that window.
				hashes := rawdb.ReadAllHashes(db, number)
				if len(hashes) == 0 {
					// Retrying at once is on purpose, because the reads slow the block write the probes race.
					continue
				}
				hash := hashes[0]
				start := time.Now()
				for ctx.Err() == nil {
					done, err := probe(ctx, hash)
					if err != nil {
						return fmt.Errorf("block %d: %w", number, err)
					}
					if done {
						next.CompareAndSwap(number, number+1)
						break
					}
					if time.Since(start) > recentBlockTimeout {
						return fmt.Errorf("block %d still not ready after %v", number, recentBlockTimeout)
					}
				}
			}
			return nil
		})
	}
	g.Wait()
}
