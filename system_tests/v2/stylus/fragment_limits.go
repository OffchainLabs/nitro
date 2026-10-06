// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"bytes"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// fragmentLimitTests assert that lowering a limit after a fragmented program activates
// leaves the program usable, and that the next activation obeys the new limit.
var fragmentLimitTests = []systest.Scenario{
	systest.Test(func(env *systest.Env) { runExecuteAfterLimitDecrease(env, lowerMaxWasmSize, false) },
		systest.Named("ExecuteWasmWithDecreasedMaxWasmSizeWasmPresent"), withFragmentedPrograms),
	systest.Test(func(env *systest.Env) { runExecuteAfterLimitDecrease(env, lowerMaxWasmSize, true) },
		systest.Named("ExecuteWasmWithDecreasedMaxWasmSizeRecoverWasm"), withFragmentedPrograms),
	systest.Test(func(env *systest.Env) { runCacheAfterLimitDecrease(env, lowerMaxWasmSize) },
		systest.Named("CacheProgramWithDecreasedMaxWasmSizeRecoverWasm"), withFragmentedPrograms),
	systest.Test(func(env *systest.Env) { runActivateAfterLimitDecrease(env, lowerMaxWasmSize) },
		systest.Named("DeployingContractBeforeAndAfterDecreaseMaxWasmSize"), withFragmentedPrograms),
	systest.Test(func(env *systest.Env) { runExecuteAfterLimitDecrease(env, lowerMaxFragmentCount, false) },
		systest.Named("ExecuteWasmWithDecreasedMaxFragmentCountWasmPresent"), withFragmentedPrograms),
	systest.Test(func(env *systest.Env) { runExecuteAfterLimitDecrease(env, lowerMaxFragmentCount, true) },
		systest.Named("ExecuteWasmWithDecreasedMaxFragmentCountRecoverWasm"), withFragmentedPrograms),
	systest.Test(func(env *systest.Env) { runCacheAfterLimitDecrease(env, lowerMaxFragmentCount) },
		systest.Named("CacheProgramWithDecreasedMaxFragmentCountRecoverWasm"), withFragmentedPrograms),
	systest.Test(func(env *systest.Env) { runActivateAfterLimitDecrease(env, lowerMaxFragmentCount) },
		systest.Named("DeployingContractBeforeAndAfterDecreaseMaxFragmentCount"), withFragmentedPrograms),
}

func runExecuteAfterLimitDecrease(env *systest.Env, lower func(*systest.Env, int), deleteModule bool) {
	root, activation := activateThenLower(env, lower)
	compiled := compiledModuleKeys(env, activation)
	if deleteModule {
		deleteCompiledModule(env, compiled)
	}

	key, value := common.Hash{}, common.HexToHash("0x121233445566")
	tx := env.L2.Info.PrepareTxTo("Owner", &root, env.L2.Info.TransferGas, nil, argsForStorageWrite(key, value))
	env.L2.SendTx(tx)
	env.L2.EnsureTxSucceeded(tx)
	stored := env.L2.CallContract(ethereum.CallMsg{To: &root, Data: argsForStorageRead(key)}, nil)
	env.Equal(value, common.BytesToHash(stored), "stored value")
	env.Equal(compiled, compiledModuleKeys(env, activation), "wasm store keys of the executed program's module")
}

func runCacheAfterLimitDecrease(env *systest.Env, lower func(*systest.Env, int)) {
	root, activation := activateThenLower(env, lower)
	compiled := compiledModuleKeys(env, activation)
	deleteCompiledModule(env, compiled)

	arbWasmCache, err := precompilesgen.NewArbWasmCache(types.ArbWasmCacheAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	tx, err := arbWasmCache.CacheProgram(&auth, root)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	cached, err := arbWasmCache.CodehashIsCached(&bind.CallOpts{Context: env.Ctx}, crypto.Keccak256Hash(env.L2.CodeAt(root, nil)))
	env.Require(err)
	env.True(cached, "program cached")
	env.Equal(compiled, compiledModuleKeys(env, activation), "wasm store keys of the cached program's module")
}

func runActivateAfterLimitDecrease(env *systest.Env, lower func(*systest.Env, int)) {
	activateThenLower(env, lower)
	// Fresh fragments give the root a new codehash, so its activation fails on the
	// lowered limit rather than as a program already up to date.
	again, _ := deployFragmentedRoot(env, systest.RustProgram("storage"), 2)
	env.L2.EnsureTxFailed(env.L2.ActivateWasmTx("Owner", again))
}

// activateThenLower activates the storage program as two fragments, then lowers a
// limit to just below what the program uses.
func activateThenLower(env *systest.Env, lower func(*systest.Env, int)) (common.Address, *types.Receipt) {
	root, wasm := deployFragmentedRoot(env, systest.RustProgram("storage"), 2)
	activation := env.L2.ActivateWasm("Owner", root)
	lower(env, len(wasm))
	return root, activation
}

func lowerMaxFragmentCount(env *systest.Env, _ int) {
	setMaxFragments(env, 1)
}

// deleteCompiledModule removes a compiled module's keys from the node's wasm store,
// so the next use has to compile it again.
func deleteCompiledModule(env *systest.Env, keys [][]byte) {
	env.NotEmpty(keys, "the activated program's module in the wasm store")
	batch := env.L2.ExecNode.Backend.BlockChain().WasmStore().NewBatch()
	for _, key := range keys {
		env.Require(batch.Delete(key))
	}
	env.Require(batch.Write())
}

// compiledModuleKeys returns the wasm store keys of the module that activation compiled,
// one for each compile target.
func compiledModuleKeys(env *systest.Env, activation *types.Receipt) [][]byte {
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, env.L2.Client)
	env.Require(err)
	activated, err := arbWasm.ParseProgramActivated(*activation.Logs[0])
	env.Require(err)

	it := env.L2.ExecNode.Backend.BlockChain().WasmStore().NewIterator(nil, nil)
	defer it.Release()
	var keys [][]byte
	for it.Next() {
		if bytes.Contains(it.Key(), activated.ModuleHash[:]) {
			keys = append(keys, bytes.Clone(it.Key()))
		}
	}
	env.Require(it.Error())
	return keys
}
