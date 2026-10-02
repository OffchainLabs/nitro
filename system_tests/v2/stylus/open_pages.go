// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var openPagesTests = []systest.Scenario{
	systest.Test(testRunProgramMaxStylusOpenPages, systest.MinArbOS(params.ArbosVersion_Stylus), withMaxOpenPages(20)),
	systest.Test(testRunProgramDelayedInboxPageLimitBypass, systest.MinArbOS(params.ArbosVersion_Stylus), withMaxOpenPages(20), systest.WithL1()),
	systest.Test(testRunProgramMaxStylusOpenPagesInitialFootprint, systest.MinArbOS(params.ArbosVersion_Stylus), withMaxOpenPages(50)),
	systest.Test(testRunProgramMaxStylusOpenPagesInitialFootprintConsensus, systest.MinArbOS(params.ArbosVersion_59)),
	systest.Test(testRunProgramNestedStylusCumulativeFootprint, systest.MinArbOS(params.ArbosVersion_59)),
	systest.Test(testRunProgramNestedStylusCumulativeFootprintNodeLevel, systest.MinArbOS(params.ArbosVersion_Stylus), withMaxOpenPages(128)),
}

func withMaxOpenPages(pages uint16) systest.TestOption {
	return systest.WithExecConfigOverride(func(c *gethexec.Config) { c.StylusTarget.MaxOpenPages = pages })
}

// testRunProgramMaxStylusOpenPages asserts that a program growing past MaxOpenPages
// runs out of gas under eth_call and is filtered by the sequencer.
func testRunProgramMaxStylusOpenPages(env *systest.Env) {
	// mem-write starts with no pages and grows to arg[0] pages.
	memWrite := env.L2.DeployWasm("Owner", systest.WatProgram("grow/mem-write"))
	under, over := []byte{5}, []byte{30}

	env.L2.CallContract(ethereum.CallMsg{To: &memWrite, Gas: 32_000_000, Data: under}, nil)
	_, err := env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &memWrite, Gas: 32_000_000, Data: over}, nil)
	env.ErrorContains(err, "out of gas", "eth_call over MaxOpenPages")

	tx := env.L2.Info.PrepareTxTo("Owner", &memWrite, 1e9, nil, under)
	env.L2.SendTx(tx)
	env.L2.EnsureTxSucceeded(tx)
	requireSequencerFilters(env, memWrite, over)
}

// testRunProgramDelayedInboxPageLimitBypass asserts that a delayed-inbox tx growing
// past MaxOpenPages still lands, because a message already on L1 can't be filtered.
func testRunProgramDelayedInboxPageLimitBypass(env *systest.Env) {
	memWrite := env.L2.DeployWasm("Owner", systest.WatProgram("grow/mem-write"))
	// One page over the limit, so the program's own gas stays small.
	overByOne := []byte{21}
	requireSequencerFilters(env, memWrite, overByOne)
	env.SendSignedTxViaL1(env.L2.Info.PrepareTxTo("Owner", &memWrite, 1e9, nil, overByOne))
}

// testRunProgramMaxStylusOpenPagesInitialFootprint asserts that MaxOpenPages applies
// to a program's initial footprint when it's called, not only to memory growth.
func testRunProgramMaxStylusOpenPagesInitialFootprint(env *systest.Env) {
	// Activation checks the footprint against the chain's 128-page limit, not MaxOpenPages.
	fixed120 := env.L2.DeployWasm("Owner", systest.WatProgram("grow/grow-120"))

	_, err := env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &fixed120, Gas: 32_000_000}, nil)
	env.ErrorContains(err, "out of gas", "eth_call over MaxOpenPages")
	requireSequencerFilters(env, fixed120, nil)
}

// testRunProgramMaxStylusOpenPagesInitialFootprintConsensus asserts that a call over the
// chain's page limit fails on-chain instead of being filtered as under MaxOpenPages.
func testRunProgramMaxStylusOpenPagesInitialFootprintConsensus(env *systest.Env) {
	fixed120 := env.L2.DeployWasm("Owner", systest.WatProgram("grow/grow-120"))
	setWasmPageLimit(env, 50)

	_, err := env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &fixed120, Gas: 32_000_000}, nil)
	env.ErrorContains(err, "out of gas", "eth_call over the chain's page limit")
	tx := env.L2.Info.PrepareTxTo("Owner", &fixed120, 1e9, nil, nil)
	env.L2.SendTx(tx)
	env.L2.EnsureTxFailed(tx)
}

// testRunProgramNestedStylusCumulativeFootprint asserts that the chain's page limit
// counts an outer program's open pages when an inner program is called.
func testRunProgramNestedStylusCumulativeFootprint(env *systest.Env) {
	outer, data := nestedFootprintCall(env)

	// Only the inner call runs out of gas, so the outer program reverts.
	_, err := env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &outer, Gas: 32_000_000, Data: data}, nil)
	env.ErrorContains(err, "execution reverted", "nested eth_call over the chain's page limit")
	tx := env.L2.Info.PrepareTxTo("Owner", &outer, 1e9, nil, data)
	env.L2.SendTx(tx)
	env.L2.EnsureTxFailed(tx)
}

// testRunProgramNestedStylusCumulativeFootprintNodeLevel asserts that MaxOpenPages
// counts an outer program's open pages when an inner program is called.
func testRunProgramNestedStylusCumulativeFootprintNodeLevel(env *systest.Env) {
	outer, data := nestedFootprintCall(env)
	// Raising the chain's page limit past the call's total leaves MaxOpenPages as the
	// only cap it exceeds, including from ArbOS 59, where the chain's limit applies too.
	setWasmPageLimit(env, 200)
	requireSequencerFilters(env, outer, data)
}

// nestedFootprintCall returns an outer program and calldata that grows it to 14 open pages,
// then calls an inner program whose 120-page footprint takes the total past 128.
func nestedFootprintCall(env *systest.Env) (common.Address, []byte) {
	inner := env.L2.DeployWasm("Owner", systest.WatProgram("grow/grow-120"))
	outer := env.L2.DeployWasm("Owner", systest.WatProgram("grow/grow-and-call"))
	return outer, append([]byte{10}, inner.Bytes()...)
}

// requireSequencerFilters asserts that the sequencer refuses a call to program.
func requireSequencerFilters(env *systest.Env, program common.Address, data []byte) {
	// A refused tx still takes a nonce from the local counter, so it comes from
	// an account nothing else sends from.
	env.L2.Info.GenerateAccount("Refused")
	tx := env.L2.Info.PrepareTxTo("Refused", &program, 1e9, nil, data)
	env.L2.TransferBalance("Faucet", "Refused", tx.Cost())
	env.ErrorContains(env.L2.Client.SendTransaction(env.Ctx, tx), state.ErrSeqFilter.Error())
}

func setWasmPageLimit(env *systest.Env, pages uint16) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	tx, err := arbOwner.SetWasmPageLimit(&auth, pages)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
}
