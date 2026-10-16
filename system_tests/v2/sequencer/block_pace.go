// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

const (
	// maxBlockSpeed is large so the measured spacing dwarfs scheduling jitter.
	maxBlockSpeed  = time.Second
	blockPaceSlack = 200 * time.Millisecond
)

var blockPaceTests = []systest.Scenario{
	// The scenario measures wall-clock block spacing, which other tests' CPU contention would skew.
	// Pinning the scheme keeps the exclusive run to one matrix cell.
	systest.Test(testRunRegularBlocksAreMaxBlockSpeedApart, systest.WithExclusive(),
		systest.WithStateScheme(systest.StateSchemeHash),
		systest.WithExecConfigOverride(func(cfg *gethexec.Config) { cfg.Sequencer.MaxBlockSpeed = maxBlockSpeed })),
}

func testRunRegularBlocksAreMaxBlockSpeedApart(env *systest.Env) {
	env.L2.Info.GenerateAccount("Recipient")
	transferEach := big.NewInt(1e12)

	// SendTransaction returns once its tx is sequenced, which puts each sequential send in its own
	// block. Each return time is when that block was produced.
	const numTxs = 12
	gaps := make([]time.Duration, 0, numTxs-1)
	var lastTx *types.Transaction
	var prev time.Time
	for i := range numTxs {
		lastTx = env.L2.Info.PrepareTx("Owner", "Recipient", env.L2.Info.TransferGas, transferEach, nil)
		env.Require(env.L2.TrySend(lastTx))
		now := time.Now()
		if i > 0 {
			gaps = append(gaps, now.Sub(prev))
		}
		prev = now
	}
	env.L2.Succeeds(lastTx, nil)

	expected := new(big.Int).Mul(big.NewInt(numTxs), transferEach)
	env.EqualBig(expected, env.L2.BalanceAt(env.L2.Info.GetAddress("Recipient")), "recipient should receive every transfer")

	for i, gap := range gaps {
		env.True(gap >= maxBlockSpeed-blockPaceSlack,
			"block gap %d (%v) is shorter than MaxBlockSpeed %v, so the throttle failed; all gaps=%v", i, gap, maxBlockSpeed, gaps)
		env.True(gap <= maxBlockSpeed+blockPaceSlack,
			"block gap %d (%v) is longer than MaxBlockSpeed %v, so blocks starved; all gaps=%v", i, gap, maxBlockSpeed, gaps)
	}
}
