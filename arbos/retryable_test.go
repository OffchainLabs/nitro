// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"math/big"
	"math/rand"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/retryables"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/util/colors"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

func TestOpenNonexistentRetryable(t *testing.T) {
	state, _ := arbosState.NewArbosMemoryBackedArbOSState()
	id := common.BigToHash(big.NewInt(978645611142))
	retryable, err := state.RetryableState().OpenRetryable(id, 0)
	Require(t, err)
	if retryable != nil {
		Fail(t)
	}
}

func TestRetryableLifecycle(t *testing.T) {
	rand.Seed(time.Now().UTC().UnixNano())
	state, statedb := arbosState.NewArbosMemoryBackedArbOSState()
	retryableState := state.RetryableState()

	lifetime := uint64(retryables.RetryableLifetimeSeconds)
	// #nosec G115
	timestampAtCreation := uint64(rand.Int63n(1 << 16))
	timeoutAtCreation := timestampAtCreation + lifetime
	currentTime := timeoutAtCreation

	setTime := func(timestamp uint64) uint64 {
		currentTime = timestamp
		// state.SetLastTimestampSeen(currentTime)
		colors.PrintGrey("Time is now ", timestamp)
		return currentTime
	}
	proveReapingDoesNothing := func() {
		stateCheck(t, statedb, false, "reaping had an effect", func() {
			evm := vm.NewEVM(vm.BlockContext{}, statedb, &params.ChainConfig{}, vm.Config{})
			Require(t, retryableState.TryToReapOneRetryable(currentTime, evm, util.TracingDuringEVM))
		})
	}
	checkQueueSize := func(expected int, message string) {
		timeoutQueueSize, err := retryableState.TimeoutQueue.Size()
		Require(t, err)
		// #nosec G115
		if timeoutQueueSize != uint64(expected) {
			Fail(t, currentTime, message, timeoutQueueSize)
		}
	}

	stateBeforeEverything := statedb.IntermediateRoot(params.Rules{IsEIP158: true})
	setTime(timestampAtCreation)

	ids := []common.Hash{}
	for i := 0; i < 8; i++ {
		id := common.BigToHash(big.NewInt(rand.Int63n(1 << 32)))
		from := testhelpers.RandomAddress()
		to := testhelpers.RandomAddress()
		beneficiary := testhelpers.RandomAddress()
		callvalue := big.NewInt(rand.Int63n(1 << 32))
		calldata := testhelpers.RandomizeSlice(make([]byte, rand.Intn(1<<12)))

		timeout := timeoutAtCreation
		_, err := retryableState.CreateRetryable(id, timeout, from, &to, callvalue, beneficiary, calldata)
		Require(t, err)
		ids = append(ids, id)
	}
	proveReapingDoesNothing()

	// Advance half way to expiration and extend each retryable's lifetime by one period
	setTime((timestampAtCreation + timeoutAtCreation) / 2)
	for _, id := range ids {
		window := currentTime + lifetime
		newTimeout, err := retryableState.Keepalive(id, currentTime, window, lifetime)
		Require(t, err, "failed to extend the retryable's lifetime")
		proveReapingDoesNothing()
		if newTimeout != timeoutAtCreation+lifetime {
			Fail(t, "new timeout is wrong", newTimeout, timeoutAtCreation+lifetime)
		}

		// prove we need to wait before keepalive can succeed again
		_, err = retryableState.Keepalive(id, currentTime, window, lifetime)
		if err == nil {
			Fail(t, "keepalive should have failed")
		}
	}
	checkQueueSize(2*len(ids), "Queue should have twice as many entries as there are retryables")

	// Advance passed the original timeout and reap half the entries in the queue
	setTime(timeoutAtCreation + 1)
	burner, _ := state.Burner.(*burn.SystemBurner)
	for range ids {
		// check that our reap pricing is reflective of the true cost
		gasBefore := burner.Burned()
		evm := vm.NewEVM(vm.BlockContext{}, statedb, &params.ChainConfig{}, vm.Config{})
		Require(t, retryableState.TryToReapOneRetryable(currentTime, evm, util.TracingDuringEVM))
		gasBurnedToReap := burner.Burned() - gasBefore
		if gasBurnedToReap != retryables.RetryableReapPrice {
			Fail(t, "reaping has been mispriced", gasBurnedToReap, retryables.RetryableReapPrice)
		}
	}
	checkQueueSize(len(ids), "Queue should have only one copy of each retryable")
	proveReapingDoesNothing()

	// Advanced passed the extended timeout and reap everything
	setTime(timeoutAtCreation + lifetime + 1)
	for _, id := range ids {
		// The retryable will be reaped, so opening it should fail
		shouldBeNil, err := retryableState.OpenRetryable(id, currentTime)
		Require(t, err)
		if shouldBeNil != nil {
			timeout, _ := shouldBeNil.CalculateTimeout()
			Fail(t, err, "read retryable after expiration", timeout, currentTime)
		}

		gasBefore := burner.Burned()
		evm := vm.NewEVM(vm.BlockContext{}, statedb, &params.ChainConfig{}, vm.Config{})
		Require(t, retryableState.TryToReapOneRetryable(currentTime, evm, util.TracingDuringEVM))
		gasBurnedToReapAndDelete := burner.Burned() - gasBefore
		if gasBurnedToReapAndDelete <= retryables.RetryableReapPrice {
			Fail(t, "deletion was cheap", gasBurnedToReapAndDelete, retryables.RetryableReapPrice)
		}

		// The retryable has been deleted, so opening it should fail
		shouldBeNil, err = retryableState.OpenRetryable(id, currentTime)
		Require(t, err)
		if shouldBeNil != nil {
			timeout, _ := shouldBeNil.CalculateTimeout()
			Fail(t, err, "read retryable after deletion", timeout, currentTime)
		}
	}
	checkQueueSize(0, "Queue should be empty")
	proveReapingDoesNothing()

	cleared, err := retryableState.TimeoutQueue.Shift()
	Require(t, err)
	if !cleared || stateBeforeEverything != statedb.IntermediateRoot(params.Rules{IsEIP158: true}) {
		Fail(t, "reaping didn't reset the state", cleared)
	}
}

func TestRetryableCleanup(t *testing.T) {
	rand.Seed(time.Now().UTC().UnixNano())
	state, statedb := arbosState.NewArbosMemoryBackedArbOSState()
	retryableState := state.RetryableState()

	id := common.BigToHash(big.NewInt(rand.Int63n(1 << 32)))
	from := testhelpers.RandomAddress()
	to := testhelpers.RandomAddress()
	beneficiary := testhelpers.RandomAddress()

	// could be non-zero because we haven't actually minted funds like going through the submit process does
	callvalue := big.NewInt(0)
	calldata := testhelpers.RandomizeSlice(make([]byte, rand.Intn(1<<12)))

	// #nosec G115
	timeout := uint64(rand.Int63n(1 << 16))
	timestamp := 2 * timeout

	stateCheck(t, statedb, false, "state has changed", func() {
		_, err := retryableState.CreateRetryable(id, timeout, from, &to, callvalue, beneficiary, calldata)
		Require(t, err)
		evm := vm.NewEVM(vm.BlockContext{}, statedb, &params.ChainConfig{}, vm.Config{})
		Require(t, retryableState.TryToReapOneRetryable(timestamp, evm, util.TracingDuringEVM))
		cleared, err := retryableState.TimeoutQueue.Shift()
		Require(t, err)
		if !cleared {
			Fail(t, "failed to reset the queue")
		}
	})
}

func TestRetryableCreate(t *testing.T) {
	state, _ := arbosState.NewArbosMemoryBackedArbOSState()
	id := common.BigToHash(big.NewInt(978645611142))
	lastTimestamp := uint64(0)

	timeout := lastTimestamp + 10000000
	from := common.BytesToAddress([]byte{3, 4, 5})
	to := common.BytesToAddress([]byte{6, 7, 8, 9})
	callvalue := big.NewInt(0)
	beneficiary := common.BytesToAddress([]byte{3, 1, 4, 1, 5, 9, 2, 6})
	calldata := make([]byte, 42)
	for i := range calldata {
		calldata[i] = byte(i + 3)
	}
	rstate := state.RetryableState()
	retryable, err := rstate.CreateRetryable(id, timeout, from, &to, callvalue, beneficiary, calldata)
	Require(t, err)

	reread, err := rstate.OpenRetryable(id, lastTimestamp)
	Require(t, err)
	if reread == nil {
		Fail(t)
	}
	equal, err := reread.Equals(retryable)
	Require(t, err)

	if !equal {
		Fail(t)
	}
}

// TestRetryableKeepaliveBeforeReap exercises the ArbosVersion_60 fix:
// Keepalive extends a retryable's effective lifetime by incrementing
// timeoutWindowsLeft, but the raw stored timeout is only advanced later by
// TryToReapOneRetryable. Before v60, OpenRetryable gated existence on the
// raw stored timeout alone, so a paying-for-extension retryable could
// appear to vanish once the original timeout passed. This test confirms
// the retryable stays reachable at v60+ in that window and goes away
// only once the effective (extended) timeout is exceeded.
func TestRetryableKeepaliveBeforeReap(t *testing.T) {
	chainConfig := chaininfo.ArbitrumDevTestChainConfig()
	chainConfig.ArbitrumChainParams.InitialArbOSVersion = params.ArbosVersion_60
	s, _ := arbosState.NewArbosMemoryBackedArbOSStateWithConfig(chainConfig)
	retryableState := s.RetryableState()

	lifetime := uint64(retryables.RetryableLifetimeSeconds)
	timestampAtCreation := uint64(1_000_000)
	originalTimeout := timestampAtCreation + lifetime

	id := common.BigToHash(big.NewInt(42))
	from := testhelpers.RandomAddress()
	to := testhelpers.RandomAddress()
	beneficiary := testhelpers.RandomAddress()
	calldata := []byte{1, 2, 3, 4}

	_, err := retryableState.CreateRetryable(id, originalTimeout, from, &to, common.Big0, beneficiary, calldata)
	Require(t, err)

	// Extend via Keepalive at mid-life. This increments timeoutWindowsLeft
	// but does not advance the stored timeout.
	midLife := timestampAtCreation + lifetime/2
	window := midLife + lifetime
	newTimeout, err := retryableState.Keepalive(id, midLife, window, lifetime)
	Require(t, err)
	if newTimeout != originalTimeout+lifetime {
		Fail(t, "unexpected keepalive result", newTimeout, originalTimeout+lifetime)
	}

	// Advance past the original (raw) timeout. The reaper has NOT run yet,
	// so the stored timeout is still originalTimeout. The retryable is
	// logically alive — effective timeout is originalTimeout+lifetime.
	now := originalTimeout + 1

	r, err := retryableState.OpenRetryable(id, now)
	Require(t, err)
	if r == nil {
		Fail(t, "OpenRetryable returned nil for a live retryable past its original stored timeout")
	}
	effTimeout, err := r.CalculateTimeout()
	Require(t, err)
	if effTimeout != originalTimeout+lifetime {
		Fail(t, "unexpected effective timeout", effTimeout, originalTimeout+lifetime)
	}

	// Past the extended lifetime: the retryable must disappear.
	beyond := originalTimeout + lifetime + 1
	r2, err := retryableState.OpenRetryable(id, beyond)
	Require(t, err)
	if r2 != nil {
		Fail(t, "OpenRetryable returned non-nil for a retryable past its extended lifetime")
	}
}

// TestRetryableKeepaliveBeforeReapPreV60 confirms the gate: before
// ArbosVersion_60, OpenRetryable keeps its legacy behavior and returns
// nil once the raw stored timeout has elapsed, even if Keepalive has
// already extended the effective lifetime.
func TestRetryableKeepaliveBeforeReapPreV60(t *testing.T) {
	chainConfig := chaininfo.ArbitrumDevTestChainConfig()
	chainConfig.ArbitrumChainParams.InitialArbOSVersion = params.ArbosVersion_51
	s, _ := arbosState.NewArbosMemoryBackedArbOSStateWithConfig(chainConfig)
	retryableState := s.RetryableState()

	lifetime := uint64(retryables.RetryableLifetimeSeconds)
	timestampAtCreation := uint64(1_000_000)
	originalTimeout := timestampAtCreation + lifetime

	id := common.BigToHash(big.NewInt(43))
	from := testhelpers.RandomAddress()
	to := testhelpers.RandomAddress()
	beneficiary := testhelpers.RandomAddress()
	calldata := []byte{1, 2, 3, 4}

	_, err := retryableState.CreateRetryable(id, originalTimeout, from, &to, common.Big0, beneficiary, calldata)
	Require(t, err)

	midLife := timestampAtCreation + lifetime/2
	window := midLife + lifetime
	_, err = retryableState.Keepalive(id, midLife, window, lifetime)
	Require(t, err)

	now := originalTimeout + 1
	r, err := retryableState.OpenRetryable(id, now)
	Require(t, err)
	if r != nil {
		Fail(t, "pre-v60 OpenRetryable should return nil past the raw stored timeout")
	}
}

func stateCheck(t *testing.T, statedb *state.StateDB, change bool, message string, scope func()) {
	stateBefore := statedb.IntermediateRoot(params.Rules{IsEIP158: true})
	dumpBefore := string(statedb.Dump(&state.DumpConfig{}))
	scope()
	if (stateBefore != statedb.IntermediateRoot(params.Rules{IsEIP158: true})) != change {
		dumpAfter := string(statedb.Dump(&state.DumpConfig{}))
		colors.PrintRed(dumpBefore)
		colors.PrintRed(dumpAfter)
		Fail(t, message)
	}
}
