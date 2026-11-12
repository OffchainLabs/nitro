// Copyright 2023-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//go:build stylustest && !race

package arbtest

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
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
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/colors"
	"github.com/offchainlabs/nitro/util/testhelpers"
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
	testLogs(t, false, withProgramArbitratorRecorder)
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
	if builder.chainConfig.ArbitrumChainParams.InitialArbOSVersion >= params.ArbosVersion_70 {
		ensure(arbOwner.AddWasmActivator(&auth, multiAddr))
	}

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

	tx, err = arbOwner.ScheduleArbOSUpgrade(&auth, params.ArbosVersion_70, 0)
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)

	TransferBalance(t, "Owner", "Owner", big.NewInt(1), builder.L2Info, builder.L2.Client, ctx)
	checkArbOSVersion(t, builder.L2, params.ArbosVersion_70, "after ArbOS 70 upgrade")
	checkStylusVersion(4)

	blockFail4 := checkFailWith("ProgramNeedsUpgrade")

	activateWasm(t, ctx, auth, l2client, keccakAddr, "keccak")
	checkStylusVersion(4)
	checkProgramVersion(4)

	blockSuccess4 := checkSucceeds()

	validateBlockRange(t, []uint64{blockFail1, blockSuccess1, blockFail2, blockSuccess2, blockFail3, blockSuccess3, blockFail4, blockSuccess4}, jit, builder)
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

func errorTest(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	programAddress := deployWasm(t, ctx, auth, l2client, rustFile("fallible"))
	multiAddr := deployWasm(t, ctx, auth, l2client, rustFile("multicall"))

	// ensure tx passes
	tx := l2info.PrepareTxTo("Owner", &programAddress, l2info.TransferGas, nil, []byte{0x01})
	Require(t, l2client.SendTransaction(ctx, tx))
	_, err := EnsureTxSucceeded(ctx, l2client, tx)
	Require(t, err)

	// ensure tx fails
	tx = l2info.PrepareTxTo("Owner", &programAddress, l2info.TransferGas, nil, []byte{0x00})
	Require(t, l2client.SendTransaction(ctx, tx))
	receipt, err := WaitForTx(ctx, l2client, tx.Hash(), 5*time.Second)
	Require(t, err)
	if receipt.Status != types.ReceiptStatusFailed {
		Fatal(t, "call should have failed")
	}

	// ensure tx recovery is correct after failing in a deeply nested call
	args := []byte{}
	for i := 0; i < 32; i++ {
		args = argsForMulticall(vm.CALL, multiAddr, nil, args)
	}
	tx = l2info.PrepareTxTo("Owner", &multiAddr, 1e9, nil, args)
	Require(t, l2client.SendTransaction(ctx, tx))
	EnsureTxFailed(t, ctx, l2client, tx)

	validateBlocks(t, 7, jit, builder)
}

func fastMathTest(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithDatabase(rawdb.DBPebble)
	})
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2client := builder.L2.Client
	defer cleanup()

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		return receipt
	}

	program := deployWasm(t, ctx, auth, l2client, rustFile("math"))

	_, tx, mock, err := localgen.DeployProgramTest(&auth, l2client)
	ensure(tx, err)
	ensure(mock.MathTest(&auth, program))

	validateBlocks(t, 6, jit, builder)
}

func testCalls(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()
	callsAddr := deployWasm(t, ctx, auth, l2client, rustFile("multicall"))

	// checks that ArbInfo.GetCode works properly
	codeFromFile, _ := readWasmFile(t, rustFile("multicall"))
	arbInfo, err := precompilesgen.NewArbInfo(types.ArbInfoAddress, l2client)
	Require(t, err)
	codeFromArbInfo, err := arbInfo.GetCode(nil, callsAddr)
	Require(t, err)
	if !bytes.Equal(codeFromFile, codeFromArbInfo) {
		t.Fatal("ArbInfo.GetCode returned wrong code")
	}

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		return receipt
	}

	expectFailure := func(to common.Address, data []byte, errMsg string) {
		t.Helper()
		msg := ethereum.CallMsg{
			To:   &to,
			Data: data,
		}
		_, err := l2client.CallContract(ctx, msg, nil)
		if err == nil {
			Fatal(t, "call should have failed with", errMsg)
		}
		expected := fmt.Sprintf("execution reverted%v", errMsg)
		if err.Error() != expected {
			Fatal(t, "wrong error", err.Error(), " ", expected)
		}

		// execute onchain for proving's sake
		tx := l2info.PrepareTxTo("Owner", &callsAddr, 1e9, nil, data)
		Require(t, l2client.SendTransaction(ctx, tx))
		EnsureTxFailed(t, ctx, l2client, tx)
	}

	storeAddr := deployWasm(t, ctx, auth, l2client, rustFile("storage"))
	keccakAddr := deployWasm(t, ctx, auth, l2client, rustFile("keccak"))
	mockAddr, tx, _, err := localgen.DeployProgramTest(&auth, l2client)
	ensure(tx, err)

	colors.PrintGrey("multicall.wasm ", callsAddr)
	colors.PrintGrey("storage.wasm   ", storeAddr)
	colors.PrintGrey("keccak.wasm    ", keccakAddr)
	colors.PrintGrey("mock.evm       ", mockAddr)

	kinds := make(map[vm.OpCode]byte)
	kinds[vm.CALL] = 0x00
	kinds[vm.DELEGATECALL] = 0x01
	kinds[vm.STATICCALL] = 0x02

	checkTree := func(opcode vm.OpCode, dest common.Address) map[common.Hash]common.Hash {
		colors.PrintBlue("Checking storage after call tree with ", opcode)
		slots := make(map[common.Hash]common.Hash)
		zeroHashBytes := common.BigToHash(common.Big0).Bytes()

		var nest func(level uint) []uint8
		nest = func(level uint) []uint8 {
			args := []uint8{}

			if level == 0 {
				// call storage.wasm
				args = append(args, kinds[opcode])
				if opcode == vm.CALL {
					args = append(args, zeroHashBytes...)
				}
				args = append(args, storeAddr[:]...)

				key := testhelpers.RandomHash()
				value := testhelpers.RandomHash()
				slots[key] = value

				// insert value @ key
				args = append(args, argsForStorageWrite(key, value)...)
				return args
			}

			// do the two following calls
			args = append(args, kinds[opcode])
			if opcode == vm.CALL {
				args = append(args, zeroHashBytes...)
			}
			args = append(args, callsAddr[:]...)
			args = append(args, 2)

			for i := 0; i < 2; i++ {
				inner := nest(level - 1)
				// #nosec G115
				args = append(args, arbmath.Uint32ToBytes(uint32(len(inner)))...)
				args = append(args, inner...)
			}
			return args
		}
		var tree []uint8
		if opcode == vm.CALL {
			tree = nest(3)[53:]
		} else {
			tree = nest(3)[21:]
		}
		tx = l2info.PrepareTxTo("Owner", &callsAddr, 1e9, nil, tree)
		ensure(tx, l2client.SendTransaction(ctx, tx))

		for key, value := range slots {
			assertStorageAt(t, ctx, l2client, dest, key, value)
		}
		return slots
	}

	slots := checkTree(vm.CALL, storeAddr)
	checkTree(vm.DELEGATECALL, callsAddr)

	colors.PrintBlue("Checking static call")
	calldata := []byte{0}
	expected := []byte{}
	for key, value := range slots {
		calldata = multicallAppend(calldata, vm.STATICCALL, storeAddr, argsForStorageRead(key))
		expected = append(expected, value[:]...)
	}
	values := sendContractCall(t, ctx, callsAddr, l2client, calldata)
	if !bytes.Equal(expected, values) {
		Fatal(t, "wrong results static call", common.Bytes2Hex(expected), common.Bytes2Hex(values))
	}
	tx = l2info.PrepareTxTo("Owner", &callsAddr, 1e9, nil, calldata)
	ensure(tx, l2client.SendTransaction(ctx, tx))

	colors.PrintBlue("Checking static call write protection")
	writeKey := append([]byte{0x1}, testhelpers.RandomHash().Bytes()...)
	writeKey = append(writeKey, testhelpers.RandomHash().Bytes()...)
	expectFailure(callsAddr, argsForMulticall(vm.STATICCALL, storeAddr, nil, writeKey), "")

	// mechanisms for creating calldata
	burnArbGas, _ := util.NewCallParser(precompilesgen.ArbosTestABI, "burnArbGas")
	customRevert, _ := util.NewCallParser(precompilesgen.ArbDebugABI, "customRevert")
	legacyError, _ := util.NewCallParser(precompilesgen.ArbDebugABI, "legacyError")
	callKeccak, _ := util.NewCallParser(localgen.ProgramTestABI, "callKeccak")
	pack := func(data []byte, err error) []byte {
		Require(t, err)
		return data
	}

	colors.PrintBlue("Calling the ArbosTest precompile (Rust => precompile)")
	testPrecompile := func(gas uint64) uint64 {
		// Call the burnArbGas() precompile from Rust
		// #nosec G115
		burn := pack(burnArbGas(big.NewInt(int64(gas))))
		args := argsForMulticall(vm.CALL, types.ArbosTestAddress, nil, burn)
		tx := l2info.PrepareTxTo("Owner", &callsAddr, 1e9, nil, args)
		receipt := ensure(tx, l2client.SendTransaction(ctx, tx))
		// The burn amount sets how many zero bytes the calldata has, and a zero
		// byte costs 4 intrinsic gas where a non-zero byte costs 16 (EIP-2028
		// rates, params.TxDataZeroGas / TxDataNonZeroGasEIP2028), so the
		// calldata charge has to come out before comparing the two burns.
		return receipt.GasUsed - receipt.GasUsedForL1 - calldataGas(args)
	}

	smallGas := testhelpers.RandomUint64(2000, 8000)
	largeGas := smallGas + testhelpers.RandomUint64(2000, 8000)
	small := testPrecompile(smallGas)
	large := testPrecompile(largeGas)

	if !arbmath.Within(large-small, largeGas-smallGas, 2) {
		// #nosec G115
		ratio := float64(int64(large)-int64(small)) / float64(int64(largeGas)-int64(smallGas))
		Fatal(t, "inconsistent burns", large, small, largeGas, smallGas, ratio)
	}

	colors.PrintBlue("Checking consensus revert data (Rust => precompile)")
	args := argsForMulticall(vm.CALL, types.ArbDebugAddress, nil, pack(customRevert(uint64(32))))
	spider := ": error Custom(32, This spider family wards off bugs: /\\oo/\\ //\\(oo)//\\ /\\oo/\\, true)"
	expectFailure(callsAddr, args, spider)

	colors.PrintBlue("Checking non-consensus revert data (Rust => precompile)")
	args = argsForMulticall(vm.CALL, types.ArbDebugAddress, nil, pack(legacyError()))
	expectFailure(callsAddr, args, "")

	colors.PrintBlue("Checking success (Rust => Solidity => Rust)")
	rustArgs := append([]byte{0x01}, []byte(spider)...)
	mockArgs := argsForMulticall(vm.CALL, mockAddr, nil, pack(callKeccak(keccakAddr, rustArgs)))
	tx = l2info.PrepareTxTo("Owner", &callsAddr, 1e9, nil, mockArgs)
	ensure(tx, l2client.SendTransaction(ctx, tx))

	colors.PrintBlue("Checking call with value (Rust => EOA)")
	eoa := testhelpers.RandomAddress()
	value := testhelpers.RandomCallValue(1e12)
	args = argsForMulticall(vm.CALL, eoa, value, []byte{})
	tx = l2info.PrepareTxTo("Owner", &callsAddr, 1e9, value, args)
	ensure(tx, l2client.SendTransaction(ctx, tx))
	balance := GetBalance(t, ctx, l2client, eoa)
	if !arbmath.BigEquals(balance, value) {
		Fatal(t, balance, value)
	}

	// checks that ArbInfo.GetBalance works properly
	balance, err = arbInfo.GetBalance(nil, eoa)
	Require(t, err)
	if !arbmath.BigEquals(balance, value) {
		Fatal(t, balance, value)
	}

	blocks := []uint64{10}
	validateBlockRange(t, blocks, jit, builder)
}

func testReturnData(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	ensure := func(tx *types.Transaction, err error) {
		t.Helper()
		Require(t, err)
		_, err = EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
	}

	readReturnDataAddr := deployWasm(t, ctx, auth, l2client, rustFile("read-return-data"))

	colors.PrintGrey("read-return-data.evm ", readReturnDataAddr)
	colors.PrintBlue("checking calls with partial return data")

	dataToSend := [4]byte{0, 1, 2, 3}
	testReadReturnData := func(callType uint32, offset uint32, size uint32, expectedSize uint32, count uint32) {
		parameters := [20]byte{}
		binary.BigEndian.PutUint32(parameters[0:4], callType)
		binary.BigEndian.PutUint32(parameters[4:8], offset)
		binary.BigEndian.PutUint32(parameters[8:12], size)
		binary.BigEndian.PutUint32(parameters[12:16], expectedSize)
		binary.BigEndian.PutUint32(parameters[16:20], count)
		callData := append(parameters[:], dataToSend[:]...)

		tx := l2info.PrepareTxTo("Owner", &readReturnDataAddr, 1e9, nil, callData)
		ensure(tx, l2client.SendTransaction(ctx, tx))
	}

	testReadReturnData(1, 0, 5, 4, 2)
	testReadReturnData(1, 0, 1, 1, 2)
	testReadReturnData(1, 5, 1, 0, 2)
	testReadReturnData(1, 0, 0, 0, 2)
	testReadReturnData(1, 0, 4, 4, 2)

	testReadReturnData(2, 0, 5, 4, 1)
	testReadReturnData(2, 0, 1, 1, 1)
	testReadReturnData(2, 5, 1, 0, 1)
	testReadReturnData(2, 0, 0, 0, 1)
	testReadReturnData(2, 0, 4, 4, 1)

	validateBlocks(t, 11, jit, builder)
}

func testCreate(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()
	createAddr := deployWasm(t, ctx, auth, l2client, rustFile("create"))
	activateAuth := auth
	activateAuth.Value = oneEth

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		return receipt
	}

	deployWasm, _ := readWasmFile(t, rustFile("storage"))
	deployCode := deployContractInitCode(deployWasm, false)
	startValue := testhelpers.RandomCallValue(1e12)
	salt := testhelpers.RandomHash()

	create := func(createArgs []byte, correctStoreAddr common.Address) {
		tx := l2info.PrepareTxTo("Owner", &createAddr, 1e9, startValue, createArgs)
		receipt := ensure(tx, l2client.SendTransaction(ctx, tx))
		createLogs := testhelpers.LogsFrom(receipt.Logs, createAddr)
		if len(createLogs) != 1 {
			Fatal(t, "expected 1 log from the create program, got", len(createLogs))
		}
		storeAddr := common.BytesToAddress(createLogs[0].Topics[0][:])
		if storeAddr == (common.Address{}) {
			Fatal(t, "failed to deploy storage.wasm")
		}
		colors.PrintBlue("deployed keccak to ", storeAddr.Hex())
		balance, err := l2client.BalanceAt(ctx, storeAddr, nil)
		Require(t, err)
		if !arbmath.BigEquals(balance, startValue) {
			Fatal(t, "storage.wasm has the wrong balance", balance, startValue)
		}

		// activate the program
		arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
		Require(t, err)
		tx, err = arbWasm.ActivateProgram(&activateAuth, storeAddr)
		if err != nil {
			if !strings.Contains(err.Error(), "ProgramUpToDate") {
				Fatal(t, err)
			}
		} else {
			_, succeedErr := EnsureTxSucceeded(ctx, l2client, tx)
			Require(t, succeedErr)
		}

		// check the program works
		key := testhelpers.RandomHash()
		value := testhelpers.RandomHash()
		tx = l2info.PrepareTxTo("Owner", &storeAddr, 1e9, nil, argsForStorageWrite(key, value))
		ensure(tx, l2client.SendTransaction(ctx, tx))
		assertStorageAt(t, ctx, l2client, storeAddr, key, value)

		if storeAddr != correctStoreAddr {
			Fatal(t, "program deployed to the wrong address", storeAddr, correctStoreAddr)
		}
	}

	create1Args := []byte{0x01}
	create1Args = append(create1Args, common.BigToHash(startValue).Bytes()...)
	create1Args = append(create1Args, deployCode...)

	create2Args := []byte{0x02}
	create2Args = append(create2Args, common.BigToHash(startValue).Bytes()...)
	create2Args = append(create2Args, salt[:]...)
	create2Args = append(create2Args, deployCode...)

	create1Addr := crypto.CreateAddress(createAddr, 1)
	create2Addr := crypto.CreateAddress2(createAddr, salt, crypto.Keccak256(deployCode))
	create(create1Args, create1Addr)
	create(create2Args, create2Addr)

	revertData := []byte("✌(✰‿✰)✌ ┏(✰‿✰)┛ ┗(✰‿✰)┓ ┗(✰‿✰)┛ ┏(✰‿✰)┓ ✌(✰‿✰)✌")
	revertArgs := []byte{0x01}
	revertArgs = append(revertArgs, common.BigToHash(startValue).Bytes()...)
	revertArgs = append(revertArgs, deployContractInitCode(revertData, true)...)

	_, tx, mock, err := localgen.DeployProgramTest(&auth, l2client)
	ensure(tx, err)
	auth.Value = startValue
	ensure(mock.CheckRevertData(&auth, createAddr, revertArgs, revertData))

	// validate just the opcodes
	blocks := []uint64{5, 6}
	validateBlockRange(t, blocks, jit, builder)
}

func testEarlyExit(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2client := builder.L2.Client
	defer cleanup()

	earlyAddress := deployWasm(t, ctx, auth, l2client, "../crates/stylus/tests/exit-early/exit-early.wat")
	panicAddress := deployWasm(t, ctx, auth, l2client, "../crates/stylus/tests/exit-early/panic-after-write.wat")

	ensure := func(tx *types.Transaction, err error) {
		t.Helper()
		Require(t, err)
		_, err = EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
	}

	_, tx, mock, err := localgen.DeployProgramTest(&auth, l2client)
	ensure(tx, err)

	// revert with the following data
	data := append([]byte{0x01}, []byte("private key: https://www.youtube.com/watch?v=dQw4w9WgXcQ")...)

	ensure(mock.CheckRevertData(&auth, earlyAddress, data, data))
	ensure(mock.CheckRevertData(&auth, panicAddress, data, []byte{}))

	validateBlocks(t, 8, jit, builder)
}

// calldataGas is the intrinsic gas a transaction pays for its calldata.
func calldataGas(data []byte) uint64 {
	var gas uint64
	for _, b := range data {
		if b == 0 {
			gas += params.TxDataZeroGas
		} else {
			gas += params.TxDataNonZeroGasEIP2028
		}
	}
	return gas
}

func sendContractCall(
	t *testing.T, ctx context.Context, to common.Address, client *ethclient.Client, data []byte,
) []byte {
	t.Helper()
	msg := ethereum.CallMsg{
		To:    &to,
		Value: big.NewInt(0),
		Data:  data,
	}
	res, err := client.CallContract(ctx, msg, nil)
	Require(t, err)
	return res
}
