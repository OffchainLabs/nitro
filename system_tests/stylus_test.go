// Copyright 2023-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//go:build stylustest && !race

package arbtest

import (
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/util/colors"
)

func withProgramArbitratorRecorder(builder *NodeBuilder) {
	builder.WithLegacyBlockRecorder()
}

func TestProgramArbitratorKeccak(t *testing.T) {
	keccakTest(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorErrors(t *testing.T) {
	errorTest(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorStorage(t *testing.T) {
	storageTest(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorTransientStorage(t *testing.T) {
	transientStorageTest(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorMath(t *testing.T) {
	fastMathTest(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorCalls(t *testing.T) {
	testCalls(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorReturnData(t *testing.T) {
	testReturnData(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorLogs(t *testing.T) {
	testLogs(t, false, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorCreate(t *testing.T) {
	testCreate(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorEvmData(t *testing.T) {
	testEvmData(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorMemory(t *testing.T) {
	testMemory(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorActivateTwice(t *testing.T) {
	testActivateTwice(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorActivateFails(t *testing.T) {
	testActivateFails(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorEarlyExit(t *testing.T) {
	testEarlyExit(t, false, withProgramArbitratorRecorder)
}

func fullRecurseTest() [][]multiCallRecurse {
	result := make([][]multiCallRecurse, 0)
	for _, op0 := range []vm.OpCode{vm.SSTORE, vm.SLOAD} {
		for _, contract0 := range []string{"multicall-rust", "multicall-evm"} {
			for _, op1 := range []vm.OpCode{vm.CALL, vm.STATICCALL, vm.DELEGATECALL} {
				for _, contract1 := range []string{"multicall-rust", "multicall-rust-b", "multicall-evm"} {
					for _, op2 := range []vm.OpCode{vm.CALL, vm.STATICCALL, vm.DELEGATECALL} {
						for _, contract2 := range []string{"multicall-rust", "multicall-rust-b", "multicall-evm"} {
							for _, op3 := range []vm.OpCode{vm.CALL, vm.STATICCALL, vm.DELEGATECALL} {
								for _, contract3 := range []string{"multicall-rust", "multicall-rust-b", "multicall-evm"} {
									recurse := make([]multiCallRecurse, 4)
									recurse[0].opcode = op0
									recurse[0].Name = contract0
									recurse[1].opcode = op1
									recurse[1].Name = contract1
									recurse[2].opcode = op2
									recurse[2].Name = contract2
									recurse[3].opcode = op3
									recurse[3].Name = contract3
									result = append(result, recurse)
								}
							}
						}
					}
				}
			}
		}
	}
	return result
}

func TestProgramLongCall(t *testing.T) {
	testProgramRecursiveCalls(t, fullRecurseTest(), true)
}

func TestProgramLongArbitratorCall(t *testing.T) {
	testProgramRecursiveCalls(t, fullRecurseTest(), false)
}

func TestProgramArbitratorStylusUpgrade(t *testing.T) {
	testStylusUpgrade(t, false, withProgramArbitratorRecorder)
}

func TestProgramArbitratorMemoryGrowMachineLimit(t *testing.T) {
	testMemoryGrowMachineLimit(t, false, withProgramArbitratorRecorder)
}

func keccakTest(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2client := builder.L2.Client
	defer cleanup()
	programAddress := deployWasm(t, ctx, auth, l2client, rustFile("keccak"))

	wasmDB := builder.L2.ExecNode.Backend.ArbInterface().BlockChain().WasmStore()
	checkWasmStoreContent(t, wasmDB, builder.execConfig.StylusTarget.WasmTargets(), 1)

	wasm, _ := readWasmFile(t, rustFile("keccak"))
	otherAddressSameCode := deployContract(t, ctx, auth, l2client, wasm)
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
	Require(t, err)

	colors.PrintBlue("program deployed to ", programAddress.Hex())
	timed(t, "activate same code", func() {
		if _, err := arbWasm.ActivateProgram(&auth, otherAddressSameCode); err == nil || !strings.Contains(err.Error(), "ProgramUpToDate") {
			Fatal(t, "activate should have failed with ProgramUpToDate", err)
		}
	})
	checkWasmStoreContent(t, wasmDB, builder.execConfig.StylusTarget.WasmTargets(), 1)

	if programAddress == otherAddressSameCode {
		Fatal(t, "expected to deploy at two separate program addresses")
	}

	stylusVersion, err := arbWasm.StylusVersion(nil)
	Require(t, err)
	statedb, err := builder.L2.ExecNode.Backend.ArbInterface().BlockChain().State()
	Require(t, err)
	codehashVersion, err := arbWasm.CodehashVersion(nil, statedb.GetCodeHash(programAddress))
	Require(t, err)
	if codehashVersion != stylusVersion || stylusVersion == 0 {
		Fatal(t, "unexpected versions", stylusVersion, codehashVersion)
	}
	programVersion, err := arbWasm.ProgramVersion(nil, programAddress)
	Require(t, err)
	if programVersion != stylusVersion || stylusVersion == 0 {
		Fatal(t, "unexpected versions", stylusVersion, programVersion)
	}
	otherVersion, err := arbWasm.ProgramVersion(nil, otherAddressSameCode)
	Require(t, err)
	if otherVersion != programVersion {
		Fatal(t, "mismatched versions", stylusVersion, programVersion)
	}

	preimage := []byte("°º¤ø,¸,ø¤°º¤ø,¸,ø¤°º¤ø,¸ nyan nyan ~=[,,_,,]:3 nyan nyan")
	correct := crypto.Keccak256Hash(preimage)

	args := []byte{0x01} // keccak the preimage once
	args = append(args, preimage...)

	timed(t, "execute", func() {
		result := sendContractCall(t, ctx, programAddress, l2client, args)
		if len(result) != 32 {
			Fatal(t, "unexpected return result: ", "result", result)
		}
		hash := common.BytesToHash(result)
		if hash != correct {
			Fatal(t, "computed hash mismatch", hash, correct)
		}
		colors.PrintGrey("keccak(x) = ", hash)
	})
	timed(t, "execute same code, different address", func() {
		result := sendContractCall(t, ctx, otherAddressSameCode, l2client, args)
		if len(result) != 32 {
			Fatal(t, "unexpected return result: ", "result", result)
		}
		hash := common.BytesToHash(result)
		if hash != correct {
			Fatal(t, "computed hash mismatch", hash, correct)
		}
		colors.PrintGrey("keccak(x) = ", hash)
	})

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		return receipt
	}

	// do a mutating call for proving's sake
	_, tx, mock, err := localgen.DeployProgramTest(&auth, l2client)
	ensure(tx, err)
	ensure(mock.CallKeccak(&auth, programAddress, args))
	ensure(mock.CallKeccak(&auth, otherAddressSameCode, args))

	validateBlocks(t, 1, jit, builder)
}

func testActivateTwice(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		return receipt
	}

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, l2client)
	Require(t, err)
	ensure(arbOwner.SetInkPrice(&auth, 1))

	wasm, _ := readWasmFile(t, rustFile("keccak"))
	keccakA := deployContract(t, ctx, auth, l2client, wasm)
	keccakB := deployContract(t, ctx, auth, l2client, wasm)

	colors.PrintBlue("keccak program A deployed to ", keccakA)
	colors.PrintBlue("keccak program B deployed to ", keccakB)

	multiAddr := deployWasm(t, ctx, auth, l2client, rustFile("multicall"))

	wasmDB := builder.L2.ExecNode.Backend.ArbInterface().BlockChain().WasmStore()
	checkWasmStoreContent(t, wasmDB, builder.execConfig.StylusTarget.WasmTargets(), 1)

	preimage := []byte("it's time to du-du-du-du d-d-d-d-d-d-d de-duplicate")

	keccakArgs := []byte{0x01} // keccak the preimage once
	keccakArgs = append(keccakArgs, preimage...)

	checkReverts := func() {
		msg := ethereum.CallMsg{
			To:   &keccakA,
			Data: keccakArgs,
		}
		_, err = l2client.CallContract(ctx, msg, nil)
		if err == nil || !strings.Contains(err.Error(), "ProgramNotActivated") {
			Fatal(t, "call should have failed with ProgramNotActivated")
		}

		// execute onchain for proving's sake
		tx := l2info.PrepareTxTo("Owner", &keccakA, 1e9, nil, keccakArgs)
		Require(t, l2client.SendTransaction(ctx, tx))
		EnsureTxFailed(t, ctx, l2client, tx)
	}

	// Calling the contract pre-activation should fail.
	checkReverts()
	checkWasmStoreContent(t, wasmDB, builder.execConfig.StylusTarget.WasmTargets(), 1)

	// mechanisms for creating calldata
	activateProgram, _ := util.NewCallParser(precompilesgen.ArbWasmABI, "activateProgram")
	legacyError, _ := util.NewCallParser(precompilesgen.ArbDebugABI, "legacyError")
	callKeccak, _ := util.NewCallParser(localgen.ProgramTestABI, "callKeccak")
	pack := func(data []byte, err error) []byte {
		Require(t, err)
		return data
	}
	mockAddr, tx, _, err := localgen.DeployProgramTest(&auth, l2client)
	ensure(tx, err)

	// Successfully activate, but then revert
	args := argsForMulticall(vm.CALL, types.ArbWasmAddress, nil, pack(activateProgram(keccakA)))
	args = multicallAppend(args, vm.CALL, types.ArbDebugAddress, pack(legacyError()))

	tx = l2info.PrepareTxTo("Owner", &multiAddr, 1e9, oneEth, args)
	Require(t, l2client.SendTransaction(ctx, tx))
	EnsureTxFailed(t, ctx, l2client, tx)

	// Ensure the revert also reverted keccak's activation
	checkReverts()
	checkWasmStoreContent(t, wasmDB, builder.execConfig.StylusTarget.WasmTargets(), 1)

	// Activate keccak program A, then call into B, which should succeed due to being the same codehash
	args = argsForMulticall(vm.CALL, types.ArbWasmAddress, oneEth, pack(activateProgram(keccakA)))
	args = multicallAppend(args, vm.CALL, mockAddr, pack(callKeccak(keccakB, keccakArgs)))

	tx = l2info.PrepareTxTo("Owner", &multiAddr, 1e9, oneEth, args)
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkWasmStoreContent(t, wasmDB, builder.execConfig.StylusTarget.WasmTargets(), 2)

	validateBlocks(t, 7, jit, builder)
}

func testStylusUpgrade(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) { b.WithArbOSVersion(params.ArbosVersion_Stylus) })
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	defer cleanup()

	ctx := builder.ctx

	l2info := builder.L2Info
	l2client := builder.L2.Client

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		return receipt
	}

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, l2client)
	Require(t, err)
	ensure(arbOwner.SetInkPrice(&auth, 1))
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
	Require(t, err)

	wasm, _ := readWasmFile(t, rustFile("keccak"))
	keccakAddr := deployContract(t, ctx, auth, l2client, wasm)

	colors.PrintBlue("keccak program deployed to ", keccakAddr)

	preimage := []byte("hello, you fool")

	keccakArgs := []byte{0x01} // keccak the preimage once
	keccakArgs = append(keccakArgs, preimage...)

	checkFailWith := func(errMessage string) uint64 {
		msg := ethereum.CallMsg{
			To:   &keccakAddr,
			Data: keccakArgs,
		}
		_, err = l2client.CallContract(ctx, msg, nil)
		if err == nil || !strings.Contains(err.Error(), errMessage) {
			Fatal(t, "call should have failed with "+errMessage, " got: "+err.Error())
		}

		// execute onchain for proving's sake
		tx := l2info.PrepareTxTo("Owner", &keccakAddr, 1e9, nil, keccakArgs)
		Require(t, l2client.SendTransaction(ctx, tx))
		return EnsureTxFailed(t, ctx, l2client, tx).BlockNumber.Uint64()
	}

	checkSucceeds := func() uint64 {
		msg := ethereum.CallMsg{
			To:   &keccakAddr,
			Data: keccakArgs,
		}
		_, err = l2client.CallContract(ctx, msg, nil)
		if err != nil {
			Fatal(t, err)
		}

		// execute onchain for proving's sake
		tx := l2info.PrepareTxTo("Owner", &keccakAddr, 1e9, nil, keccakArgs)
		Require(t, l2client.SendTransaction(ctx, tx))
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		if err != nil {
			Fatal(t, err)
		}
		return receipt.BlockNumber.Uint64()
	}

	checkStylusVersion := func(wantStylusVersion uint16) {
		t.Helper()

		stylusVersion, err := arbWasm.StylusVersion(nil)
		Require(t, err)
		if stylusVersion != wantStylusVersion {
			Fatal(t, "unexpected stylus version", "got", stylusVersion, "want", wantStylusVersion)
		}
	}

	checkProgramVersion := func(wantProgramVersion uint16) {
		t.Helper()

		programVersion, err := arbWasm.ProgramVersion(nil, keccakAddr)
		Require(t, err)
		if programVersion != wantProgramVersion {
			Fatal(t, "unexpected program version", "got", programVersion, "want", wantProgramVersion)
		}
	}

	// Calling the contract pre-activation should fail.
	blockFail1 := checkFailWith("ProgramNotActivated")
	checkStylusVersion(1)

	activateWasm(t, ctx, auth, l2client, keccakAddr, "keccak")
	checkStylusVersion(1)
	checkProgramVersion(1)

	blockSuccess1 := checkSucceeds()

	tx, err := arbOwner.ScheduleArbOSUpgrade(&auth, params.ArbosVersion_31, 0)
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)

	// generate traffic to perform the upgrade
	TransferBalance(t, "Owner", "Owner", big.NewInt(1), builder.L2Info, builder.L2.Client, ctx)
	checkArbOSVersion(t, builder.L2, params.ArbosVersion_31, "after ArbOS 31 upgrade")
	checkStylusVersion(2)

	blockFail2 := checkFailWith("ProgramNeedsUpgrade")

	activateWasm(t, ctx, auth, l2client, keccakAddr, "keccak")
	checkStylusVersion(2)
	checkProgramVersion(2)

	blockSuccess2 := checkSucceeds()

	tx, err = arbOwner.ScheduleArbOSUpgrade(&auth, params.ArbosVersion_59, 0)
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)

	// generate traffic to perform the upgrade
	TransferBalance(t, "Owner", "Owner", big.NewInt(1), builder.L2Info, builder.L2.Client, ctx)
	checkArbOSVersion(t, builder.L2, params.ArbosVersion_59, "after ArbOS 59 upgrade")
	checkStylusVersion(3)

	blockFail3 := checkFailWith("ProgramNeedsUpgrade")

	activateWasm(t, ctx, auth, l2client, keccakAddr, "keccak")
	checkStylusVersion(3)
	checkProgramVersion(3)

	blockSuccess3 := checkSucceeds()

	validateBlockRange(t, []uint64{blockFail1, blockSuccess1, blockFail2, blockSuccess2, blockFail3, blockSuccess3}, jit, builder)
}

func testActivateFails(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithDatabase(rawdb.DBPebble)
	})
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2client := builder.L2.Client
	defer cleanup()

	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
	Require(t, err)

	badExportWasm, _ := readWasmFile(t, watFile("bad-mods/bad-export"))
	auth.GasLimit = 32000000 // skip gas estimation
	badExportAddr := deployContract(t, ctx, auth, l2client, badExportWasm)

	blockToValidate := uint64(0)
	timed(t, "activate bad-export", func() {
		auth.Value = oneEth
		tx, err := arbWasm.ActivateProgram(&auth, badExportAddr)
		Require(t, err)
		txRes, err := WaitForTx(ctx, l2client, tx.Hash(), time.Second*5)
		Require(t, err)
		if txRes.Status != 0 {
			Fatal(t, "bad-export transaction did not fail")
		}
		gotError := arbutil.DetailTxError(ctx, l2client, tx, txRes)
		if !strings.Contains(gotError.Error(), "reserved symbol") {
			Fatal(t, "unexpected error: ", gotError)
		}
		Require(t, err)
		blockToValidate = txRes.BlockNumber.Uint64()
	})

	validateBlockRange(t, []uint64{blockToValidate}, jit, builder)
}
