// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"time"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var maintenanceTests = []systest.Scenario{
	systest.Test(testRunMaintenanceWithoutSeqCoordinator,
		systest.WithLogCapture(slog.LevelInfo),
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

	maintenance := env.Group()
	maintenance.Go(func(ctx context.Context) error {
		env.L2.Consensus.MaintenanceRunner.MaybeRunMaintenance(ctx)
		return nil
	})
	maintenance.Wait()

	env.WaitForLog("Execution is not running maintenance anymore, maintenance completed successfully")
	env.WaitForLog("Flushed trie db through maintenance completed successfully")

	for i := 2; i < 3+numberOfTransfers; i++ {
		account := fmt.Sprintf("User%d", i)
		env.EqualBig(big.NewInt(1e12), env.L2.BalanceAt(env.L2.Info.GetAddress(account)), "balance of "+account)
	}
}
