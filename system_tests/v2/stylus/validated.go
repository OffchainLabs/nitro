// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// validatedCells registers run validated on the default block recorder for the cell's state scheme,
// plus a chain-tip twin pinned to hash, because a path cell already validates on chain-tip.
func validatedCells(name string, run systest.Scenario, opts ...systest.TestOption) []systest.Scenario {
	return []systest.Scenario{
		systest.Test(run, slices.Concat([]systest.TestOption{systest.Named(name), systest.WithL1(), systest.WithSequencer(systest.Validates())}, opts)...),
		systest.Test(run, slices.Concat([]systest.TestOption{systest.Named(name + "ChainTip"), systest.WithL1(), systest.WithSequencer(systest.Validates()), systest.WithChainTipBlockRecorder(), systest.WithStateScheme(systest.StateSchemeHash)}, opts)...),
	}
}

// targetCells registers program without validation for all wasm targets and for the local target alone.
// JIT validation requests only the local target, so the arch set can't change the validation result.
func targetCells(name string, program func([]string) systest.Scenario, opts ...systest.TestOption) []systest.Scenario {
	return []systest.Scenario{
		systest.Test(program(allArchs), slices.Concat([]systest.TestOption{systest.Named(name + "AllWasmTargets"), withExtraArchs(allArchs...)}, opts)...),
		systest.Test(program(localArch), slices.Concat([]systest.TestOption{systest.Named(name + "OnlyLocalTarget"), withExtraArchs(localArch...)}, opts)...),
	}
}

// withExtraArchs compiles activated programs for archs as well as the local target.
func withExtraArchs(archs ...string) systest.TestOption {
	return systest.WithExecConfigOverride(func(c *gethexec.Config) { c.StylusTarget.ExtraArchs = slices.Clone(archs) })
}

// requireWasmStore asserts that the node's wasm store holds exactly modules compiled modules,
// each compiled for the local target and extraArchs and nothing else.
func requireWasmStore(env *systest.Env, extraArchs []string, modules int) {
	config := programs.StylusTargetConfig{ExtraArchs: extraArchs}
	env.Require(config.Validate())
	want := config.WasmTargets()

	store := env.L2.ExecNode.Backend.BlockChain().WasmStore()
	hashes := map[common.Hash]bool{}
	it := store.NewIterator([]byte{0x00, 'w'}, nil)
	defer it.Release()
	for it.Next() {
		env.Equal(rawdb.WasmKeyLen, len(it.Key()), "wasm store key length")
		hashes[common.BytesToHash(it.Key()[rawdb.WasmPrefixLen:])] = true
	}
	env.Require(it.Error())
	env.Len(hashes, modules, "compiled modules in the wasm store")

	for hash := range hashes {
		for _, arch := range allArchs {
			target := rawdb.WasmTarget(arch)
			asm, err := rawdb.ReadActivatedAsm(store, target, hash)
			env.Require(err)
			env.Equal(slices.Contains(want, target), len(asm) > 0, "module %v compiled for %v", hash, target)
		}
	}
}

// upgradeArbOS schedules an immediate upgrade to version and sends a tx so a block applies it.
func upgradeArbOS(env *systest.Env, version uint64) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	env.L2.Succeeds(arbOwner.ScheduleArbOSUpgrade(&auth, version, 0))
	env.L2.TransferBalance("Owner", "Owner", common.Big1)

	statedb, err := env.L2.ExecNode.Backend.BlockChain().State()
	env.Require(err)
	state, err := arbosState.OpenSystemArbosState(statedb, nil, true)
	env.Require(err)
	env.Equal(version, state.ArbOSVersion(), "ArbOS version after the upgrade")
}
