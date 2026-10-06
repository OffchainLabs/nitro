// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"encoding/binary"
	"os"
	"slices"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbcompress"
	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var (
	withContractLimitArbOS = systest.WithArbOS(params.ArbosVersion_StylusContractLimit)
	beforeContractLimit    = systest.WithArbOS(params.ArbosVersion_StylusContractLimit - 1)
	withAllWasmTargets     = systest.WithExecConfigOverride(func(c *gethexec.Config) {
		c.StylusTarget.ExtraArchs = []string{string(rawdb.TargetWavm), string(rawdb.TargetArm64), string(rawdb.TargetAmd64), string(rawdb.TargetHost)}
	})
	withFragmentedPrograms = systest.Compose(withContractLimitArbOS, withAllWasmTargets)
	// The sequencer would otherwise refuse a cheap revert instead of mining it.
	withMinedReverts = systest.WithExecConfigOverride(func(c *gethexec.Config) { c.Sequencer.MaxRevertGasReject = 0 })
)

var fragmentTests = []systest.Scenario{
	systest.Test(testRunFragmentedContractValidation, withFragmentedPrograms),
	systest.Test(testRunFragmentActivationChargesPerFragmentCodeRead, withFragmentedPrograms),
	systest.Test(testRunCantActivateStylusFragmentContract, withFragmentedPrograms),
	systest.Test(testRunDeployStylusRootContractGreaterThanMaxCodeSize, withFragmentedPrograms,
		systest.WithChainConfigOverride(func(c *params.ChainConfig) { c.ArbitrumChainParams.MaxCodeSize = 2500 }),
	),
	systest.Test(testRunCantActivateRootContractBiggerThanMaxWasmSize, withFragmentedPrograms),
	systest.Test(testRunArbOwnerModifyingMaxFragmentCount, withContractLimitArbOS),
	systest.Test(testRunFragmentedContractFailsBeforeArbOS60, beforeContractLimit),
	systest.Test(testRunArbOwnerPublicGetMaxFragmentCountFailsBeforeArbOS60, beforeContractLimit),
	systest.Test(testRunArbOwnerSetMaxFragmentCountFailsBeforeArbOS60, beforeContractLimit, withMinedReverts),
}

var fragmentValidationCases = []struct {
	name          string
	fragments     int
	sizeDelta     int
	wrongDict     bool
	reverseOrder  bool
	wantActivates bool
}{
	{name: "two fragments", fragments: 2, wantActivates: true},
	{name: "one fragment", fragments: 1, wantActivates: true},
	{name: "zero fragments", fragments: 0},
	{name: "more fragments than the limit", fragments: 5},
	{name: "decompressed size too small", fragments: 2, sizeDelta: -1},
	{name: "decompressed size too big", fragments: 2, sizeDelta: 1},
	{name: "wrong dictionary", fragments: 2, wrongDict: true},
	{name: "fragments out of order", fragments: 2, reverseOrder: true},
}

func testRunFragmentedContractValidation(env *systest.Env) {
	for _, dict := range []arbcompress.Dictionary{arbcompress.EmptyDictionary, arbcompress.StylusProgramDictionary} {
		for _, tc := range fragmentValidationCases {
			fragments, wasm := fragmentProgram(env, systest.RustProgram("storage"), tc.fragments, dict)
			addresses := deployFragments(env, fragments)
			if tc.reverseOrder {
				slices.Reverse(addresses)
			}
			declared := dict
			if tc.wrongDict {
				declared = (dict + 1) % 2
			}
			root := env.L2.DeployCode("Owner", rootContractCode(len(wasm)+tc.sizeDelta, addresses, declared))
			tx := env.L2.ActivateWasmTx("Owner", root)
			env.Logf("activating a root contract with %s, dictionary %d", tc.name, dict)
			if tc.wantActivates {
				env.L2.EnsureTxSucceeded(tx)
			} else {
				env.L2.EnsureTxFailed(tx)
			}
		}
	}
}

// testRunFragmentActivationChargesPerFragmentCodeRead asserts that activating a program
// split in two costs a cold read of the second fragment plus the copied words the split adds.
func testRunFragmentActivationChargesPerFragmentCodeRead(env *systest.Env) {
	file := systest.RustProgram("storage")
	one, _ := fragmentProgram(env, file, 1, fragmentDictionary)
	two, _ := fragmentProgram(env, file, 2, fragmentDictionary)
	copyCost := func(fragment []byte) uint64 { return programs.ToWordSize(uint64(len(fragment))) * params.CopyGas }
	want := params.ColdAccountAccessCostEIP2929 + copyCost(two[0]) + copyCost(two[1]) - copyCost(one[0])

	rootOne, _ := deployFragmentedRoot(env, file, 1)
	rootTwo, _ := deployFragmentedRoot(env, file, 2)
	activateOne := env.L2.ActivateWasm("Owner", rootOne)
	activateTwo := env.L2.ActivateWasm("Owner", rootTwo)
	env.Equal(want, activateTwo.GasUsedForL2()-activateOne.GasUsedForL2(), "activation gas for the second fragment")
}

func testRunCantActivateStylusFragmentContract(env *systest.Env) {
	fragments, _ := fragmentProgram(env, systest.RustProgram("storage"), 1, fragmentDictionary)
	fragment := env.L2.DeployCode("Owner", fragments[0])
	env.L2.EnsureTxFailed(env.L2.ActivateWasmTx("Owner", fragment))
}

func testRunDeployStylusRootContractGreaterThanMaxCodeSize(env *systest.Env) {
	compressed, _ := compressProgram(env, systest.RustProgram("storage"), fragmentDictionary)
	whole := append(state.NewStylusPrefix(byte(fragmentDictionary)), compressed...)
	env.ErrorContains(deployCodeError(env, whole), vm.ErrMaxCodeSizeExceeded.Error())

	root, _ := deployFragmentedRoot(env, systest.RustProgram("storage"), 2)
	env.L2.ActivateWasm("Owner", root)
}

func testRunCantActivateRootContractBiggerThanMaxWasmSize(env *systest.Env) {
	root, wasm := deployFragmentedRoot(env, systest.RustProgram("storage"), 2)
	lowerMaxWasmSize(env, len(wasm))
	env.L2.EnsureTxFailed(env.L2.ActivateWasmTx("Owner", root))
}

func testRunArbOwnerModifyingMaxFragmentCount(env *systest.Env) {
	arbOwnerPublic, err := precompilesgen.NewArbOwnerPublic(types.ArbOwnerPublicAddress, env.L2.Client)
	env.Require(err)
	requireMaxFragments := func(want uint8) {
		got, err := arbOwnerPublic.GetMaxStylusContractFragments(&bind.CallOpts{Context: env.Ctx})
		env.Require(err)
		env.Equal(want, got, "max Stylus contract fragments")
	}

	requireMaxFragments(4)
	for _, count := range []uint8{1, 3} {
		setMaxFragments(env, count)
		requireMaxFragments(count)
	}
}

func testRunFragmentedContractFailsBeforeArbOS60(env *systest.Env) {
	fragments, _ := fragmentProgram(env, systest.RustProgram("storage"), 2, fragmentDictionary)
	env.ErrorContains(deployCodeError(env, fragments[0]), vm.ErrInvalidCode.Error())
}

func testRunArbOwnerPublicGetMaxFragmentCountFailsBeforeArbOS60(env *systest.Env) {
	arbOwnerPublic, err := precompilesgen.NewArbOwnerPublic(types.ArbOwnerPublicAddress, env.L2.Client)
	env.Require(err)
	_, err = arbOwnerPublic.GetMaxStylusContractFragments(&bind.CallOpts{Context: env.Ctx})
	env.True(err != nil, "GetMaxStylusContractFragments succeeded before ArbOS 60")
}

func testRunArbOwnerSetMaxFragmentCountFailsBeforeArbOS60(env *systest.Env) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	// Estimation fails on a call that reverts.
	auth.GasLimit = 32_000_000
	tx, err := arbOwner.SetMaxStylusContractFragments(&auth, 10)
	env.Require(err)
	env.L2.EnsureTxFailed(tx)
}

func lowerMaxWasmSize(env *systest.Env, wasmSize int) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	// #nosec G115 -- the test program is a few kilobytes
	tx, err := arbOwner.SetWasmMaxSize(&auth, uint32(wasmSize-1))
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
}

func setMaxFragments(env *systest.Env, count uint8) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	tx, err := arbOwner.SetMaxStylusContractFragments(&auth, count)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
}

const fragmentDictionary = arbcompress.StylusProgramDictionary

// compressProgram returns file's program compressed with dict, and its decompressed wasm.
func compressProgram(env *systest.Env, file string, dict arbcompress.Dictionary) ([]byte, []byte) {
	source, err := os.ReadFile(file)
	env.Require(err)
	wasm, err := programs.Wat2Wasm(source)
	env.Require(err)
	compressed, err := arbcompress.Compress(wasm, arbcompress.LEVEL_WELL, dict)
	env.Require(err)
	return compressed, wasm
}

// fragmentProgram returns the code of count fragment contracts that together hold
// file's program compressed with dict, and the program's decompressed wasm.
func fragmentProgram(env *systest.Env, file string, count int, dict arbcompress.Dictionary) ([][]byte, []byte) {
	compressed, wasm := compressProgram(env, file, dict)
	if count == 0 {
		return nil, wasm
	}
	var fragments [][]byte
	for chunk := range slices.Chunk(compressed, (len(compressed)+count-1)/count) {
		fragments = append(fragments, append(state.NewStylusFragmentPrefix(), chunk...))
	}
	env.Len(fragments, count, "fragments of a %d-byte program", len(compressed))
	return fragments, wasm
}

func deployFragments(env *systest.Env, fragments [][]byte) []common.Address {
	addresses := make([]common.Address, 0, len(fragments))
	for _, fragment := range fragments {
		addresses = append(addresses, env.L2.DeployCode("Owner", fragment))
	}
	return addresses
}

func rootContractCode(wasmSize int, fragments []common.Address, dict arbcompress.Dictionary) []byte {
	code := state.NewStylusRootPrefix(byte(dict))
	// #nosec G115 -- the test program is a few kilobytes
	code = binary.BigEndian.AppendUint32(code, uint32(wasmSize))
	for _, fragment := range fragments {
		code = append(code, fragment.Bytes()...)
	}
	return code
}

// deployFragmentedRoot deploys file's program as count fragments behind a root
// contract, and returns the root and the program's decompressed wasm.
func deployFragmentedRoot(env *systest.Env, file string, count int) (common.Address, []byte) {
	fragments, wasm := fragmentProgram(env, file, count, fragmentDictionary)
	return env.L2.DeployCode("Owner", rootContractCode(len(wasm), deployFragments(env, fragments), fragmentDictionary)), wasm
}

// deployCodeError returns the error estimating a deploy of code, which is where a
// node refuses code it can't deploy.
func deployCodeError(env *systest.Env, code []byte) error {
	initCode := program.New().ReturnViaCodeCopy(code).Bytes()
	_, err := env.L2.Client.EstimateGas(env.Ctx, ethereum.CallMsg{From: env.L2.Info.GetAddress("Owner"), Data: initCode})
	return err
}
