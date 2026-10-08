// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
)

// TestExternalL1AmsterdamTransition runs nitro against an external L1 that
// starts BEFORE the Amsterdam hardfork and activates it mid-chain, mirroring
// a mainnet fork activation under a running node: headers change shape (the
// EIP-7928 blockAccessListHash and EIP-7843 slotNumber fields appear at the
// fork block), the gas model switches under the batch poster, and posting
// must simply continue. External-only: the in-process L1 runs the fork geth,
// which has no Amsterdam rules.
func TestExternalL1AmsterdamTransition(t *testing.T) {
	if externall1.ResolveFork(t) != forks.Amsterdam {
		t.Skip("requires NITRO_TEST_L1_FORK=amsterdam")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Far enough ahead that setup blocks can't cross it by wall clock; we
	// jump over it explicitly with AdvanceL1Time.
	// #nosec G115
	amsterdamTime := uint64(time.Now().Unix()) + 30000
	builder := NewNodeBuilder(ctx).DefaultConfig(t, true).
		WithExternalL1GenesisOverrides(map[string]interface{}{
			"amsterdamTime": amsterdamTime,
		})
	// The time jump puts the L1 head ~8h ahead of the wall clock; the
	// sequencer refuses to sequence when the L1 timestamp is more than
	// max-acceptable-timestamp-delta ahead of local time.
	builder.execConfig.Sequencer.MaxAcceptableTimestampDelta = 12 * time.Hour
	cleanup := builder.Build(t)
	defer cleanup()

	l1RPC := builder.L1.Client.Client()

	// Pre-fork: headers must NOT carry the Amsterdam fields, and the typed
	// header must reproduce the RPC hash (checked inside the helper).
	assertAmsterdamHeaderFields := func(phase string, want bool) {
		t.Helper()
		var block map[string]json.RawMessage
		Require(t, l1RPC.CallContext(ctx, &block, "eth_getBlockByNumber", "latest", false))
		value, ok := block["blockAccessListHash"]
		got := ok && len(value) > 0 && strings.TrimSpace(string(value)) != "null"
		if got != want {
			t.Fatalf("%s: blockAccessListHash presence = %v, want %v", phase, got, want)
		}
		fork := forks.Osaka
		if want {
			fork = forks.Amsterdam
		}
		externall1.VerifyHeader(t, ctx, l1RPC, fork)
	}
	assertAmsterdamHeaderFields("pre-fork", false)

	// Pre-fork batch posting: an L2 transfer must land in a batch on the
	// pre-Amsterdam L1.
	builder.L2Info.GenerateAccount("TransitionUser")
	_, preForkReceipt := builder.L2.TransferBalance(t, "Owner", "TransitionUser", big.NewInt(1e12), builder.L2Info)
	waitForFindInboxBatch(
		t,
		builder.L2.ConsensusNode,
		arbutil.MessageIndex(preForkReceipt.BlockNumber.Uint64()),
		10*time.Second,
		200*time.Millisecond,
	)

	// Cross the fork: jump the L1 head timestamp past amsterdamTime.
	pollUntilNoError(t, ctx, 60*time.Second, 100*time.Millisecond, "L1 timestamp past amsterdamTime", func() error {
		readCtx, cancelRead := externalL1CallCtx(ctx)
		defer cancelRead()
		head, err := builder.L1.Client.HeaderByNumber(readCtx, nil)
		if err != nil {
			t.Logf("HeaderByNumber failed (will retry): %v", err)
			return fmt.Errorf("HeaderByNumber: %w", err)
		}
		if head.Time >= amsterdamTime {
			return nil
		}
		advanceCtx, cancelAdvance := externalL1CallCtx(ctx)
		defer cancelAdvance()
		// #nosec G115
		if err := builder.L1.AdvanceL1Time(advanceCtx, time.Duration(amsterdamTime-head.Time+1)*time.Second); err != nil {
			t.Logf("AdvanceL1Time failed (will retry): %v", err)
			return fmt.Errorf("AdvanceL1Time: %w", err)
		}
		return fmt.Errorf("head timestamp %d has not reached amsterdamTime %d", head.Time, amsterdamTime)
	})

	// Post-fork: the very same chain now produces Amsterdam headers, and the
	// typed header still reproduces the RPC hash.
	assertAmsterdamHeaderFields("post-fork", true)

	// Post-fork batch posting: nitro must keep operating across the fork.
	_, postForkReceipt := builder.L2.TransferBalance(t, "Owner", "TransitionUser", big.NewInt(1e12), builder.L2Info)
	waitForFindInboxBatch(
		t,
		builder.L2.ConsensusNode,
		arbutil.MessageIndex(postForkReceipt.BlockNumber.Uint64()),
		10*time.Second,
		200*time.Millisecond,
	)

	t.Log("Nitro followed the L1 through the Amsterdam activation")
}
