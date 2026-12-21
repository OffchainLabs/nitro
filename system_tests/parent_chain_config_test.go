// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/offchainlabs/nitro/arbnode/parent"
	"github.com/offchainlabs/nitro/util/headerreader"
	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
)

// TestParentChainEthConfigForkTransition verifies that the ParentChain poller
// detects when the parent chain transitions through a fork that changes the
// blob schedule (e.g., Osaka -> BPO1).
func TestParentChainEthConfigForkTransition(t *testing.T) {
	if fork := externall1.ResolveFork(t); fork != forks.Osaka {
		t.Skipf("tests the Osaka-to-BPO1 transition and requires NITRO_TEST_L1_FORK=osaka, got %v", fork)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Pick an activation far enough in the future that setup cannot cross it,
	// then advance the external L1 explicitly after observing Osaka.
	// #nosec G115 -- current Unix time is non-negative
	bpo1Time := uint64(time.Now().Unix()) + 30000
	blobSchedule := &params.BlobScheduleConfig{
		Cancun: params.DefaultCancunBlobConfig,
		Prague: params.DefaultPragueBlobConfig,
		BPO1:   params.DefaultBPO1BlobConfig,
	}
	builder := NewNodeBuilder(ctx).DefaultConfig(t, true).WithExternalL1GenesisOverrides(map[string]interface{}{
		"bpo1Time":     bpo1Time,
		"blobSchedule": blobSchedule,
	})
	cleanup := builder.Build(t)
	defer cleanup()

	l1HeaderReader, err := headerreader.New(
		ctx,
		builder.L1.Client,
		func() *headerreader.Config { return &headerreader.TestConfig },
		nil,
	)
	Require(t, err)
	l1HeaderReader.Start(ctx)
	defer l1HeaderReader.StopAndWait()

	l1ChainID, err := builder.L1.Client.ChainID(ctx)
	Require(t, err)
	testConfig := parent.Config{ConfigPollInterval: 200 * time.Millisecond}
	pc := parent.NewParentChainWithConfig(
		ctx,
		l1ChainID,
		l1HeaderReader,
		func() *parent.Config { return &testConfig },
	)
	pc.Start(ctx)
	defer pc.StopAndWait()

	logBlobConfig := func(phase string, cfg, expect *params.BlobConfig) {
		if cfg == nil {
			t.Logf("%s: cached blob config is nil (expected target=%d max=%d)", phase, expect.Target, expect.Max)
			return
		}
		t.Logf("%s: cached blob config target=%d max=%d updateFraction=%d (expected target=%d max=%d)",
			phase, cfg.Target, cfg.Max, cfg.UpdateFraction, expect.Target, expect.Max)
	}

	var lastPhase1Cfg *params.BlobConfig
	defer func() {
		logBlobConfig("Phase 1 (Osaka)", lastPhase1Cfg, params.DefaultPragueBlobConfig)
	}()
	pollUntil(t, ctx, 15*time.Second, 200*time.Millisecond, "initial Osaka blob config", func() bool {
		lastPhase1Cfg = pc.CachedBlobConfig()
		return lastPhase1Cfg != nil &&
			lastPhase1Cfg.Target == params.DefaultPragueBlobConfig.Target &&
			lastPhase1Cfg.Max == params.DefaultPragueBlobConfig.Max
	})

	var postBPO1Header *types.Header
	pollUntilNoError(t, ctx, 60*time.Second, 100*time.Millisecond, "L1 timestamp past BPO1Time", func() error {
		readCtx, cancelRead := externalL1CallCtx(ctx)
		defer cancelRead()
		head, err := builder.L1.Client.HeaderByNumber(readCtx, nil)
		if err != nil {
			t.Logf("HeaderByNumber failed (will retry): %v", err)
			return fmt.Errorf("HeaderByNumber: %w", err)
		}
		if head.Time >= bpo1Time {
			postBPO1Header = head
			return nil
		}
		advanceCtx, cancelAdvance := externalL1CallCtx(ctx)
		defer cancelAdvance()
		// Retry if another L1 submission happens to be in flight.
		// #nosec G115 -- the subtraction is guarded by the comparison above
		if err := builder.L1.AdvanceL1Time(advanceCtx, time.Duration(bpo1Time-head.Time+1)*time.Second); err != nil {
			t.Logf("AdvanceL1Time failed (will retry): %v", err)
			return fmt.Errorf("AdvanceL1Time: %w", err)
		}
		return fmt.Errorf("head timestamp %d has not reached bpo1Time %d", head.Time, bpo1Time)
	})

	var lastPhase2Cfg *params.BlobConfig
	defer func() {
		logBlobConfig("Phase 2 (BPO1)", lastPhase2Cfg, params.DefaultBPO1BlobConfig)
	}()
	pollUntil(t, ctx, 30*time.Second, 200*time.Millisecond, "blob config transition to BPO1", func() bool {
		lastPhase2Cfg = pc.CachedBlobConfig()
		return lastPhase2Cfg != nil &&
			lastPhase2Cfg.Target == params.DefaultBPO1BlobConfig.Target &&
			lastPhase2Cfg.Max == params.DefaultBPO1BlobConfig.Max
	})

	maxBlobGas, err := pc.MaxBlobGasPerBlock(ctx, postBPO1Header)
	Require(t, err)
	// #nosec G115
	expectedMaxBlobGas := uint64(params.DefaultBPO1BlobConfig.Max) * params.BlobTxBlobGasPerBlob
	if maxBlobGas != expectedMaxBlobGas {
		t.Errorf("MaxBlobGasPerBlock after BPO1: got %d, want %d", maxBlobGas, expectedMaxBlobGas)
	}
}
