// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"errors"
	"math/big"
	"math/rand"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

const (
	nonceFailureExpiry = time.Second
	rejectionDeadline  = nonceFailureExpiry + 5*time.Second
	queueFullCacheSize = 5
)

var nonceTests = []systest.Scenario{
	systest.Test(testRunSequencerParallelNonces, systest.WithoutChainOwner(),
		systest.WithDBEngine(systest.DBEnginePebble),
		systest.WithExecConfigOverride(func(cfg *gethexec.Config) { cfg.Sequencer.NonceFailureCacheExpiry = time.Minute })),
	systest.Test(testRunSequencerNonceTooHigh, systest.WithoutChainOwner(),
		systest.WithExecConfigOverride(func(cfg *gethexec.Config) { cfg.Sequencer.NonceFailureCacheExpiry = nonceFailureExpiry })),
	systest.Test(testRunSequencerNonceTooHighQueueFull, systest.WithoutChainOwner(),
		systest.WithExecConfigOverride(func(cfg *gethexec.Config) {
			cfg.Sequencer.NonceFailureCacheSize = queueFullCacheSize
			cfg.Sequencer.NonceFailureCacheExpiry = time.Minute
		})),
}

func testRunSequencerParallelNonces(env *systest.Env) {
	env.L2.Info.GenerateAccount("Destination")

	for range 10 {
		env.Go(func() error {
			for range 10 {
				tx := env.L2.Info.PrepareTx("Owner", "Destination", env.L2.Info.TransferGas, common.Big1, nil)
				// Sleep a random amount of time up to 20 milliseconds
				time.Sleep(time.Millisecond * time.Duration(rand.Intn(20)))
				if err := env.L2.Client.SendTransaction(env.Ctx, tx); err != nil {
					return err
				}
			}
			return nil
		})
	}

	addr := env.L2.Info.GetAddress("Destination")
	env.WaitFor("destination balance to reach 100", func() bool {
		return env.L2.BalanceAt(addr).Cmp(big.NewInt(100)) == 0
	})
}

func testRunSequencerNonceTooHigh(env *systest.Env) {
	env.L2.Info.GetInfoWithPrivKey("Owner").Nonce.Add(1)

	before := time.Now()
	tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, common.Big0, nil)
	err := env.L2.Client.SendTransaction(env.Ctx, tx)
	elapsed := time.Since(before)

	env.ErrorContains(err, core.ErrNonceTooHigh.Error())
	env.True(elapsed <= rejectionDeadline,
		"sequencer took %v to reject a nonce-too-high transaction, past the %v deadline", elapsed, rejectionDeadline)
}

func testRunSequencerNonceTooHighQueueFull(env *systest.Env) {
	const count = 15

	var rejected atomic.Uint64
	for range count {
		env.L2.Info.GetInfoWithPrivKey("Owner").Nonce.Add(1)
		tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, common.Big0, nil)
		env.Go(func() error {
			if err := env.L2.Client.SendTransaction(env.Ctx, tx); err == nil {
				return errors.New("no error when nonce was too high")
			}
			rejected.Add(1)
			return nil
		})
	}

	overflowed := uint64(count - queueFullCacheSize)
	env.WaitFor("the sequencer to reject every transaction the nonce failure cache has no room for", func() bool {
		return rejected.Load() >= overflowed
	})
	// Settle before the exact count: reaching it proves nothing about the
	// parked transactions, and a cache that parks none passes the wait above.
	time.Sleep(time.Second)
	env.Equal(overflowed, rejected.Load())
}
