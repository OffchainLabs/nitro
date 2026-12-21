// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

var (
	defaultArchs = programs.DefaultStylusTargetConfig.ExtraArchs
	allArchs     = []string{string(rawdb.TargetWavm), string(rawdb.TargetArm64), string(rawdb.TargetAmd64), string(rawdb.TargetHost)}
	localArch    = []string{string(rawdb.LocalTarget())}
)

func init() {
	validatedCells("ProgramKeccak", programKeccak(defaultArchs), withStylusFloor)
	targetCells("ProgramKeccak", programKeccak, withStylusFloor)
	validatedCells("ProgramActivateTwice", programActivateTwice(defaultArchs), withStylusFloor, withMinedReverts)
	targetCells("ProgramActivateTwice", programActivateTwice, withStylusFloor, withMinedReverts)
	validatedCells("StylusUpgrade", testRunStylusUpgrade, systest.WithArbOS(params.ArbosVersion_Stylus), systest.UpgradesArbOS(params.ArbosVersion_70), withMinedReverts)
	validatedCells("ProgramActivateFails", testRunProgramActivateFails, withStylusFloor,
		// The failure's reason is read by replaying the activation as an eth_call.
		systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) { c.Exec.StylusTarget.AllowOffchainActivation = true }),
	)
	// ArbWasm.MinInitGas reverts before ArbOS 32.
	systest.Test(testRunStylusPrecompileMethodsSimple, systest.MinArbOS(params.ArbosVersion_StylusChargingFixes))
	systest.Test(testRunProgramActivationLogs, withStylusFloor)
	// ArbWasmCache.CacheProgram requires ArbOS 31.
	systest.Test(testRunProgramCacheManager, systest.MinArbOS(params.ArbosVersion_StylusFixes), withMinedReverts)
}

var (
	oneEth          = big.NewInt(params.Ether)
	withStylusFloor = systest.MinArbOS(params.ArbosVersion_Stylus)
)

// programKeccak checks that a second copy of activated code is already active, computes the same
// keccak, and adds no module to the wasm store.
func programKeccak(archs []string) systest.Scenario {
	return func(env *systest.Env) {
		program := env.L2.DeployWasm("Owner", systest.RustProgram("keccak"))
		requireWasmStore(env, archs, 1)
		sameCode := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
		arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, env.L2.Client)
		env.Require(err)

		auth := env.L2.TransactOpts("Owner")
		_, err = arbWasm.ActivateProgram(&auth, sameCode)
		env.ErrorContains(err, "ProgramUpToDate", "activating a second copy of the same code")
		requireWasmStore(env, archs, 1)

		stylusVersion, err := arbWasm.StylusVersion(env.L2.CallOpts())
		env.Require(err)
		env.True(stylusVersion != 0, "Stylus version 0")
		codehashVersion, err := arbWasm.CodehashVersion(env.L2.CallOpts(), crypto.Keccak256Hash(env.L2.CodeAt(program, nil)))
		env.Require(err)
		env.Equal(stylusVersion, codehashVersion, "codehash version")
		for _, address := range []common.Address{program, sameCode} {
			version, err := arbWasm.ProgramVersion(env.L2.CallOpts(), address)
			env.Require(err)
			env.Equal(stylusVersion, version, "program version of %v", address)
		}

		preimage := []byte("°º¤ø,¸,ø¤°º¤ø,¸,ø¤°º¤ø,¸ nyan nyan ~=[,,_,,]:3 nyan nyan")
		// The first byte is the number of rounds.
		args := append([]byte{0x01}, preimage...)
		for _, address := range []common.Address{program, sameCode} {
			hash := env.L2.CallContract(ethereum.CallMsg{To: &address, Data: args}, nil)
			env.Equal(crypto.Keccak256(preimage), hash, "keccak from %v", address)
		}

		// The eth_calls above never enter a block, so these txs are what validation re-executes.
		_, mock := deployProgramTest(env)
		for _, address := range []common.Address{program, sameCode} {
			auth := env.L2.TransactOpts("Owner")
			env.L2.Succeeds(mock.CallKeccak(&auth, address, args))
		}
	}
}

// programActivateTwice checks that a reverted activation leaves the program inactive, and that
// activating one program activates every program with the same codehash.
func programActivateTwice(archs []string) systest.Scenario {
	return func(env *systest.Env) {
		setInkPrice(env, 1)
		keccakA := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
		keccakB := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
		multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
		env.L2.AllowActivation(multicall)
		requireWasmStore(env, archs, 1)

		keccakArgs := append([]byte{0x01}, []byte("it's time to du-du-du-du d-d-d-d-d-d-d de-duplicate")...)
		requireCall(env, keccakA, keccakArgs, "ProgramNotActivated")
		requireWasmStore(env, archs, 1)

		activateProgram, _ := util.NewCallParser(precompilesgen.ArbWasmABI, "activateProgram")
		legacyError, _ := util.NewCallParser(precompilesgen.ArbDebugABI, "legacyError")
		callKeccak, _ := util.NewCallParser(localgen.ProgramTestABI, "callKeccak")
		pack := func(data []byte, err error) []byte {
			env.Require(err)
			return data
		}
		mockAddress, _ := deployProgramTest(env)

		// A revert after the activation undoes it.
		args := systest.ArgsForMulticall(vm.CALL, types.ArbWasmAddress, nil, pack(activateProgram(keccakA)))
		args = systest.MulticallAppend(args, vm.CALL, types.ArbDebugAddress, pack(legacyError()))
		tx := env.L2.Info.PrepareTxTo("Owner", &multicall, 1e9, oneEth, args)
		env.L2.Reverts(tx, env.L2.TrySend(tx))
		requireCall(env, keccakA, keccakArgs, "ProgramNotActivated")
		requireWasmStore(env, archs, 1)

		// Activating A activates B, which has the same codehash.
		args = systest.ArgsForMulticall(vm.CALL, types.ArbWasmAddress, oneEth, pack(activateProgram(keccakA)))
		args = systest.MulticallAppend(args, vm.CALL, mockAddress, pack(callKeccak(keccakB, keccakArgs)))
		tx = env.L2.Info.PrepareTxTo("Owner", &multicall, 1e9, oneEth, args)
		env.L2.Send(tx)
		requireWasmStore(env, archs, 2)
	}
}

// testRunStylusUpgrade checks that each ArbOS upgrade raising the Stylus version leaves an activated
// program needing reactivation.
func testRunStylusUpgrade(env *systest.Env) {
	setInkPrice(env, 1)
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, env.L2.Client)
	env.Require(err)
	keccak := env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("keccak"))
	args := append([]byte{0x01}, []byte("hello, you fool")...)

	requireVersions := func(stylus uint16, program uint16) {
		got, err := arbWasm.StylusVersion(env.L2.CallOpts())
		env.Require(err)
		env.Equal(stylus, got, "Stylus version")
		if program != 0 {
			got, err = arbWasm.ProgramVersion(env.L2.CallOpts(), keccak)
			env.Require(err)
			env.Equal(program, got, "program version")
		}
	}

	requireCall(env, keccak, args, "ProgramNotActivated")
	requireVersions(1, 0)
	env.L2.ActivateWasm("Owner", keccak)
	requireVersions(1, 1)
	requireCall(env, keccak, args, "")

	for i, version := range []uint64{params.ArbosVersion_StylusFixes, params.ArbosVersion_59, params.ArbosVersion_70} {
		upgradeArbOS(env, version)
		// #nosec G115 -- i is 0, 1 or 2
		stylus := uint16(i + 2)
		requireVersions(stylus, 0)
		requireCall(env, keccak, args, "ProgramNeedsUpgrade")
		env.L2.ActivateWasm("Owner", keccak)
		requireVersions(stylus, stylus)
		requireCall(env, keccak, args, "")
	}
}

// testRunProgramActivateFails checks that activating a program with a reserved export fails, and
// that the failure names the reason.
func testRunProgramActivateFails(env *systest.Env) {
	badExport := env.L2.DeployUnactivatedWasm("Owner", systest.WatProgram("bad-mods/bad-export"))
	tx := env.L2.ActivateWasmTx("Owner", badExport)
	receipt := env.L2.Reverts(tx, nil)
	env.ErrorContains(arbutil.DetailTxError(env.Ctx, env.L2.Client, tx, receipt), "reserved symbol")
}

// testRunStylusPrecompileMethodsSimple checks that each ArbOwner Wasm setter reads back through ArbWasm.
func testRunStylusPrecompileMethodsSimple(env *systest.Env) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, env.L2.Client)
	env.Require(err)
	program := env.L2.DeployWasm("Owner", systest.RustProgram("keccak"))
	codehash := crypto.Keccak256Hash(env.L2.CodeAt(program, nil))
	auth := env.L2.TransactOpts("Owner")

	const expiryDays = 1
	env.L2.Succeeds(arbOwner.SetWasmExpiryDays(&auth, expiryDays))
	requireGetter(env, "ExpiryDays", uint16(expiryDays), func() (uint16, error) { return arbWasm.ExpiryDays(env.L2.CallOpts()) })
	timeLeft, err := arbWasm.ProgramTimeLeft(env.L2.CallOpts(), program)
	env.Require(err)
	// Activation time is kept in whole hours, so up to an hour of the expiry has passed.
	env.True(expiryDays*24*3600-timeLeft <= 3600, "ProgramTimeLeft %d for an expiry of %d days", timeLeft, expiryDays)

	env.L2.Succeeds(arbOwner.SetWasmBlockCacheSize(&auth, 100))
	requireGetter(env, "BlockCacheSize", uint16(100), func() (uint16, error) { return arbWasm.BlockCacheSize(env.L2.CallOpts()) })
	env.L2.Succeeds(arbOwner.SetWasmFreePages(&auth, 3))
	requireGetter(env, "FreePages", uint16(3), func() (uint16, error) { return arbWasm.FreePages(env.L2.CallOpts()) })
	env.L2.Succeeds(arbOwner.SetWasmInitCostScalar(&auth, 4))
	requireGetter(env, "InitCostScalar", uint64(4), func() (uint64, error) { return arbWasm.InitCostScalar(env.L2.CallOpts()) })
	env.L2.Succeeds(arbOwner.SetInkPrice(&auth, 5))
	requireGetter(env, "InkPrice", uint32(5), func() (uint32, error) { return arbWasm.InkPrice(env.L2.CallOpts()) })
	env.L2.Succeeds(arbOwner.SetWasmKeepaliveDays(&auth, 0))
	requireGetter(env, "KeepaliveDays", uint16(0), func() (uint16, error) { return arbWasm.KeepaliveDays(env.L2.CallOpts()) })
	env.L2.Succeeds(arbOwner.SetWasmMaxStackDepth(&auth, 6))
	requireGetter(env, "MaxStackDepth", uint32(6), func() (uint32, error) { return arbWasm.MaxStackDepth(env.L2.CallOpts()) })

	// Gas settings this low make MinInitGas return its floors.
	env.L2.Succeeds(arbOwner.SetWasmMinInitGas(&auth, 1, 1))
	minInitGas, err := arbWasm.MinInitGas(env.L2.CallOpts())
	env.Require(err)
	env.Equal(uint64(programs.MinInitGasUnits), minInitGas.Gas, "MinInitGas gas")
	env.Equal(uint64(programs.MinCachedGasUnits), minInitGas.Cached, "MinInitGas cached")

	env.L2.Succeeds(arbOwner.SetWasmPageGas(&auth, 7))
	requireGetter(env, "PageGas", uint16(7), func() (uint16, error) { return arbWasm.PageGas(env.L2.CallOpts()) })
	env.L2.Succeeds(arbOwner.SetWasmPageLimit(&auth, 8))
	requireGetter(env, "PageLimit", uint16(8), func() (uint16, error) { return arbWasm.PageLimit(env.L2.CallOpts()) })
	_, err = arbWasm.PageRamp(env.L2.CallOpts())
	env.Require(err)

	asmSize, err := arbWasm.CodehashAsmSize(env.L2.CallOpts(), codehash)
	env.Require(err)
	env.True(asmSize != 0, "CodehashAsmSize is 0")
	// A keepalive is allowed because KeepaliveDays is now 0.
	keepaliveAuth := env.L2.TransactOpts("Owner")
	keepaliveAuth.Value = oneEth
	env.L2.Succeeds(arbWasm.CodehashKeepalive(&keepaliveAuth, codehash))
}

// testRunProgramActivationLogs checks that activation emits one ProgramActivated log naming the program.
func testRunProgramActivationLogs(env *systest.Env) {
	program := env.L2.DeployUnactivatedWasm("Owner", systest.WatProgram("memory"))
	receipt := env.L2.ActivateWasm("Owner", program)
	arbWasmLogs := testhelpers.LogsFrom(receipt.Logs, types.ArbWasmAddress)
	env.Len(arbWasmLogs, 1, "activation logs")

	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, env.L2.Client)
	env.Require(err)
	activated, err := arbWasm.ParseProgramActivated(*arbWasmLogs[0])
	env.Require(err)
	env.True(activated.Version != 0, "activated at version 0")
	env.Equal(program, activated.Program, "activated program")
	env.Equal(crypto.Keccak256Hash(env.L2.CodeAt(program, nil)), common.Hash(activated.Codehash), "activated codehash")
}

// testRunProgramCacheManager checks that only a cache manager or a chain owner can cache or evict a
// program, and that a cached call charges the cached init gas.
func testRunProgramCacheManager(env *systest.Env) {
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, env.L2.Client)
	env.Require(err)
	arbWasmCache, err := precompilesgen.NewArbWasmCache(types.ArbWasmCacheAddress, env.L2.Client)
	env.Require(err)
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	owner := env.L2.TransactOpts("Owner")
	setInkPrice(env, 10_000)

	env.L2.Info.GenerateAccount("Anyone")
	env.L2.TransferBalance("Owner", "Anyone", new(big.Int).Mul(oneEth, big.NewInt(32)))
	user := env.L2.TransactOpts("Anyone")
	user.GasLimit = 3e6
	// deny asserts that tx fails as a call. The binding has already sent it.
	deny := func(tx *types.Transaction, err error) {
		env.Require(err)
		_, err = env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: tx.To(), Data: tx.Data(), From: user.From}, nil)
		env.True(err != nil, "call to %v should have failed", tx.To())
	}

	program := env.L2.DeployUnactivatedWasm("Anyone", systest.RustProgram("keccak"))
	codehash := crypto.Keccak256Hash(env.L2.CodeAt(program, nil))

	manager, tx, mock, err := localgen.DeploySimpleCacheManager(&owner, env.L2.Client)
	env.L2.Succeeds(tx, err)
	deny(mock.CacheProgram(&user, program))
	deny(mock.EvictProgram(&user, program))
	isManager, err := arbWasmCache.IsCacheManager(env.L2.CallOpts(), manager)
	env.Require(err)
	env.True(!isManager, "manager before AddWasmCacheManager")

	env.L2.Succeeds(arbOwner.AddWasmCacheManager(&owner, manager))
	isManager, err = arbWasmCache.IsCacheManager(env.L2.CallOpts(), manager)
	env.Require(err)
	env.True(isManager, "manager after AddWasmCacheManager")
	managers, err := arbWasmCache.AllCacheManagers(env.L2.CallOpts())
	env.Require(err)
	env.Equal([]common.Address{manager}, managers, "cache managers")

	// An inactive or missing program can be evicted but not cached.
	deny(mock.CacheProgram(&user, program))
	env.L2.Succeeds(mock.EvictProgram(&user, program))
	deny(mock.CacheProgram(&user, testhelpers.RandomAddress()))
	env.L2.Succeeds(mock.EvictProgram(&user, testhelpers.RandomAddress()))

	env.L2.AllowActivation(user.From)
	env.L2.ActivateWasm("Anyone", program)
	env.L2.Succeeds(mock.CacheProgram(&user, program))
	cached, err := arbWasmCache.CodehashIsCached(env.L2.CallOpts(), codehash)
	env.Require(err)
	env.True(cached, "program cached")

	keccak := func() uint64 {
		tx := env.L2.Info.PrepareTxTo("Owner", &program, 1e9, nil, []byte{0x00})
		return env.L2.Send(tx).GasUsedForL2()
	}
	env.L2.Succeeds(mock.EvictProgram(&user, program))
	miss := keccak()
	env.L2.Succeeds(mock.CacheProgram(&user, program))
	hit := keccak()
	initGas, err := arbWasm.ProgramInitGas(env.L2.CallOpts(), program)
	env.Require(err)
	env.Equal(miss-initGas.Gas, hit-initGas.GasWhenCached, "gas apart from the program's init gas")

	env.Empty(env.L2.Succeeds(mock.CacheProgram(&user, program)).Logs, "logs from caching a cached program")
	evicted, err := arbWasmCache.ParseUpdateProgramCache(*env.L2.Succeeds(mock.EvictProgram(&user, program)).Logs[0])
	env.Require(err)
	env.Equal(manager, evicted.Manager, "evicting manager")
	env.True(!evicted.Cached, "eviction log says cached")
	recached, err := arbWasmCache.ParseUpdateProgramCache(*env.L2.Succeeds(mock.CacheProgram(&user, program)).Logs[0])
	env.Require(err)
	env.Equal(codehash, common.Hash(recached.Codehash), "cached codehash")
	env.True(recached.Cached, "cache log says evicted")

	isOwner, err := arbOwner.IsChainOwner(env.L2.CallOpts(), owner.From)
	env.Require(err)
	env.True(isOwner, "Owner is a chain owner")
	env.L2.Succeeds(arbWasmCache.EvictCodehash(&owner, codehash))
	env.L2.Succeeds(arbWasmCache.CacheProgram(&owner, program))

	env.L2.Succeeds(arbOwner.RemoveWasmCacheManager(&owner, manager))
	deny(mock.EvictProgram(&user, program))
	cached, err = arbWasmCache.CodehashIsCached(env.L2.CallOpts(), codehash)
	env.Require(err)
	env.True(cached, "program still cached")
	managers, err = arbWasmCache.AllCacheManagers(env.L2.CallOpts())
	env.Require(err)
	env.Empty(managers, "cache managers after RemoveWasmCacheManager")
}

// requireCall asserts that sending args to the contract succeeds, or fails with reason when
// reason isn't empty, both as an eth_call and on-chain.
func requireCall(env *systest.Env, to common.Address, args []byte, reason string) {
	tx := env.L2.Info.PrepareTxTo("Owner", &to, 1e9, nil, args)
	if reason == "" {
		env.L2.CallContract(ethereum.CallMsg{To: &to, Data: args}, nil)
		env.L2.Send(tx)
		return
	}
	_, err := env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &to, Data: args}, nil)
	env.ErrorContains(err, reason)
	env.L2.Reverts(tx, env.L2.TrySend(tx))
}

func setInkPrice(env *systest.Env, price uint32) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	env.L2.Succeeds(arbOwner.SetInkPrice(&auth, price))
}

func deployProgramTest(env *systest.Env) (common.Address, *localgen.ProgramTest) {
	auth := env.L2.TransactOpts("Owner")
	address, tx, mock, err := localgen.DeployProgramTest(&auth, env.L2.Client)
	env.L2.Succeeds(tx, err)
	return address, mock
}

func requireGetter[T comparable](env *systest.Env, name string, want T, get func() (T, error)) {
	got, err := get()
	env.Require(err)
	env.Equal(want, got, "ArbWasm.%s after the ArbOwner setter", name)
}
