// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package messaging

import (
	"encoding/json"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
)

// amsterdamTime is far enough ahead that setup blocks can't cross it by wall
// clock. The scenario jumps over it with AdvanceTime.
var amsterdamTime = uint64(time.Now().Unix()) + 30000 // #nosec G115 -- current Unix time is non-negative

var amsterdamTransitionTests = []systest.Scenario{
	systest.Test(testRunExternalL1AmsterdamTransition,
		systest.WithL1(),
		systest.RequireL1Fork(forks.Amsterdam),
		systest.WithL1GenesisOverrides(map[string]any{"amsterdamTime": amsterdamTime}),
		// The time jump puts the L1 head ~8h ahead of the wall clock; the
		// sequencer refuses to sequence when the L1 timestamp is more than
		// max-acceptable-timestamp-delta ahead of local time.
		systest.WithExecConfigOverride(func(c *gethexec.Config) {
			c.Sequencer.MaxAcceptableTimestampDelta = 12 * time.Hour
		}),
	),
}

// testRunExternalL1AmsterdamTransition runs nitro against an external L1 that
// starts BEFORE the Amsterdam hardfork and activates it mid-chain, mirroring
// a mainnet fork activation under a running node: headers change shape (the
// EIP-7928 blockAccessListHash and EIP-7843 slotNumber fields appear at the
// fork block), the gas model switches under the batch poster, and posting
// must simply continue.
func testRunExternalL1AmsterdamTransition(env *systest.Env) {
	l1RPC := env.L1.Client.Client()

	// Pre-fork: headers must NOT carry the Amsterdam fields, and the typed
	// header must reproduce the RPC hash (checked inside the helper).
	assertAmsterdamHeaderFields := func(phase string, want bool) {
		var block map[string]json.RawMessage
		env.Require(l1RPC.CallContext(env.Ctx, &block, "eth_getBlockByNumber", "latest", false))
		value, ok := block["blockAccessListHash"]
		got := ok && len(value) > 0 && strings.TrimSpace(string(value)) != "null"
		env.Equal(want, got, "%s: blockAccessListHash presence", phase)
		fork := forks.Osaka
		if want {
			fork = forks.Amsterdam
		}
		env.Require(externall1.VerifyHeader(env.Ctx, l1RPC, fork), phase)
	}
	assertAmsterdamHeaderFields("pre-fork", false)

	// Pre-fork batch posting: an L2 transfer must land in a batch on the
	// pre-Amsterdam L1.
	env.L2.Info.GenerateAccount("TransitionUser")
	_, preForkReceipt := env.L2.TransferBalance("Owner", "TransitionUser", big.NewInt(1e12))
	env.L2.WaitForBatchContaining(arbutil.MessageIndex(preForkReceipt.BlockNumber.Uint64()))

	// Cross the fork: jump the L1 head timestamp past amsterdamTime.
	head := env.L1.HeaderByNumber(nil)
	env.True(head.Time < amsterdamTime, "the L1 head at %d already passed amsterdamTime %d", head.Time, amsterdamTime)
	env.L1.AdvanceTime(time.Duration(amsterdamTime-head.Time) * time.Second) // #nosec G115 -- positive per the check above, and at most 30000 seconds

	// Post-fork: the very same chain now produces Amsterdam headers, and the
	// typed header still reproduces the RPC hash.
	assertAmsterdamHeaderFields("post-fork", true)

	// Post-fork batch posting: nitro must keep operating across the fork.
	_, postForkReceipt := env.L2.TransferBalance("Owner", "TransitionUser", big.NewInt(1e12))
	env.L2.WaitForBatchContaining(arbutil.MessageIndex(postForkReceipt.BlockNumber.Uint64()))
}
