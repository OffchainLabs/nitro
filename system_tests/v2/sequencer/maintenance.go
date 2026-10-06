// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var maintenanceTests = []systest.Scenario{
	systest.Test(testRunMaintenanceWithoutSeqCoordinator,
		systest.WithLogCapture(),
		systest.WithNodeConfigOverride(func(c *arbnode.Config) { c.Maintenance.Enable = true }),
		systest.WithExecConfigOverride(func(c *gethexec.Config) {
			c.Caching.TrieTimeLimitBeforeFlushMaintenance = time.Duration(math.MaxInt64) // effectively execution will always suggest to run maintenance
		})),
}

func testRunMaintenanceWithoutSeqCoordinator(env *systest.Env) {
	numberOfTransfers := 10
	for i := 2; i < 3+numberOfTransfers; i++ {
		account := fmt.Sprintf("User%d", i)
		env.L2.Info.GenerateAccount(account)
		env.L2.TransferBalance("Owner", account, big.NewInt(1e12))
	}

	maybeRunMaintenanceDone := make(chan struct{})
	env.Go(func() error {
		env.L2.Consensus.MaintenanceRunner.MaybeRunMaintenance(env.Ctx)
		close(maybeRunMaintenanceDone)
		return nil
	})
	ctx, cancel := context.WithTimeout(env.Ctx, 10*time.Second)
	defer cancel()
	select {
	case <-maybeRunMaintenanceDone:
	case <-ctx.Done():
		env.Require(ctx.Err(), "maintenance did not complete in time")
	}

	env.WaitForLog("Execution is not running maintenance anymore, maintenance completed successfully")
	env.WaitForLog("Flushed trie db through maintenance completed successfully")

	// checks that balances are correct after maintenance
	for i := 2; i < 3+numberOfTransfers; i++ {
		account := fmt.Sprintf("User%d", i)
		env.EqualBig(big.NewInt(1e12), env.L2.BalanceAt(env.L2.Info.GetAddress(account)), "balance of "+account)
	}
}
