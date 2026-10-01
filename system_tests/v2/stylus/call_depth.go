// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

const stylusCallDepthLimit = 3

var callDepthTests = []systest.Scenario{
	systest.Test(testRunStylusCallDepthLimit,
		systest.MinArbOS(params.ArbosVersion_Stylus),
		systest.WithExecConfigOverride(func(c *gethexec.Config) {
			c.StylusTarget.MaxStylusCallDepth = stylusCallDepthLimit
			// Raised from the 5s default, which flaked the v1 program tests' eth_calls on CI.
			c.RPC.RPCEVMTimeout = 30 * time.Second
		}),
	),
}

// testRunStylusCallDepthLimit asserts that --execution.stylus-target.max-stylus-call-depth
// allows an eth_call chain of Stylus frames at the limit and reverts one frame past it.
// The gate applies off-chain only, which is why the scenario uses eth_call.
func testRunStylusCallDepthLimit(env *systest.Env) {
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))

	// The top-level entry is depth 1, and each wrap around the leaf adds a frame.
	argsAtDepth := func(depth int) []byte {
		args := multicallEmptyArgs()
		for range depth - 1 {
			args = argsForMulticall(vm.CALL, multicall, nil, args)
		}
		return args
	}

	env.L2.CallContract(ethereum.CallMsg{To: &multicall, Gas: 32_000_000, Data: argsAtDepth(stylusCallDepthLimit)}, nil)

	// ErrStylusCallDepthExceeded reaches eth_call as a generic revert. The unit test in
	// arbos/tx_processor_stylus_depth_test.go asserts the sentinel itself.
	overLimit := ethereum.CallMsg{To: &multicall, Gas: 32_000_000, Data: argsAtDepth(stylusCallDepthLimit + 1)}
	_, err := env.L2.Client.CallContract(env.Ctx, overLimit, nil)
	env.ErrorContains(err, "execution reverted", "eth_call one frame past the Stylus call depth limit")
}
