// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	_ "github.com/ethereum/go-ethereum/eth/tracers/js"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbcompress"
	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/colors"
	"github.com/offchainlabs/nitro/util/testhelpers"
	"github.com/offchainlabs/nitro/validator/valnode"
)

var oneEth = arbmath.UintToBig(1e18)

var allWasmTargets = []string{string(rawdb.TargetWavm), string(rawdb.TargetArm64), string(rawdb.TargetAmd64), string(rawdb.TargetHost)}

var localTargetOnly = []string{string(rawdb.LocalTarget())}

func testProgramRecorderModes(t *testing.T, run func(t *testing.T, recorderOpt func(*NodeBuilder))) {
	for _, tc := range blockRecorderTestCases() {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			run(t, func(builder *NodeBuilder) {
				builder.execConfig.RecordingDatabase.Mode = tc.recorderMode
				builder.RequireScheme(t, tc.stateScheme)
			})
		})
	}
}

func testProgramDefaultRecorderOnly(t *testing.T, run func(t *testing.T, recorderOpt func(*NodeBuilder))) {
	run(t, func(*NodeBuilder) {})
}

func TestProgramKeccak(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		t.Run("WithDefaultWasmTargets", func(t *testing.T) {
			keccakTest(t, true, recorderOpt)
		})

		t.Run("WithAllWasmTargets", func(t *testing.T) {
			keccakTest(t, true, recorderOpt, func(builder *NodeBuilder) {
				builder.WithExtraArchs(allWasmTargets)
			})
		})

		t.Run("WithOnlyLocalTarget", func(t *testing.T) {
			keccakTest(t, true, recorderOpt, func(builder *NodeBuilder) {
				builder.WithExtraArchs(localTargetOnly)
			})
		})
	})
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

func TestProgramActivateTwice(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		t.Run("WithDefaultWasmTargets", func(t *testing.T) {
			testActivateTwice(t, true, recorderOpt)
		})
		t.Run("WithAllWasmTargets", func(t *testing.T) {
			testActivateTwice(t, true, recorderOpt, func(builder *NodeBuilder) {
				builder.WithExtraArchs(allWasmTargets)
			})
		})
		t.Run("WithOnlyLocalTarget", func(t *testing.T) {
			testActivateTwice(t, true, recorderOpt, func(builder *NodeBuilder) {
				builder.WithExtraArchs([]string{string(rawdb.LocalTarget())})
			})
		})
	})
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

func TestStylusUpgrade(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testStylusUpgrade(t, true, recorderOpt)
	})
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

func TestProgramErrors(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		errorTest(t, true, recorderOpt)
	})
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

func TestProgramStorage(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		storageTest(t, true, recorderOpt)
	})
}

func storageTest(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()
	programAddress := deployWasm(t, ctx, auth, l2client, rustFile("storage"))

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		return receipt
	}

	key := testhelpers.RandomHash()
	value := testhelpers.RandomHash()
	tx := l2info.PrepareTxTo("Owner", &programAddress, l2info.TransferGas, nil, argsForStorageWrite(key, value))
	receipt := ensure(tx, l2client.SendTransaction(ctx, tx))

	assertStorageAt(t, ctx, l2client, programAddress, key, value)

	validateBlocks(t, 2, jit, builder)

	// Captures a block_inputs json file for the block that included the
	// storage write transaction. Include wasm targets necessary for arbitrator
	// prover and jit binaries, plus the original wasm source so runners that
	// compile stylus programs on the fly (e.g. SP1) can use the recording.
	recordBlock(t, receipt.BlockNumber.Uint64(), builder, rawdb.TargetWavm, rawdb.TargetWasm, rawdb.LocalTarget())
}

func TestProgramTransientStorage(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		transientStorageTest(t, true, recorderOpt)
	})
}

func transientStorageTest(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	storage := deployWasm(t, ctx, auth, l2client, rustFile("storage"))
	multicall := deployWasm(t, ctx, auth, l2client, rustFile("multicall"))

	trans := func(args []byte) []byte {
		args[0] += 2
		return args
	}

	zero := common.Hash{}
	keys := []common.Hash{}
	values := []common.Hash{}
	stored := []common.Hash{}
	args := argsForMulticall(vm.CALL, storage, nil, trans(argsForStorageWrite(zero, zero)))

	for i := 0; i < 8; i++ {
		keys = append(keys, testhelpers.RandomHash())
		values = append(values, testhelpers.RandomHash())
		if i%2 == 0 {
			args = multicallAppend(args, vm.CALL, storage, argsForStorageWrite(keys[i], values[i]))
			args = multicallAppend(args, vm.CALL, storage, argsForStorageRead(keys[i]))
			stored = append(stored, values[i])
		} else {
			args = multicallAppend(args, vm.CALL, storage, trans(argsForStorageWrite(keys[i], values[i])))
			args = multicallAppend(args, vm.CALL, storage, trans(argsForStorageRead(keys[i])))
			stored = append(stored, zero)
		}
	}

	// do an onchain call
	tx := l2info.PrepareTxTo("Owner", &multicall, l2info.TransferGas, nil, args)
	Require(t, l2client.SendTransaction(ctx, tx))
	_, err := EnsureTxSucceeded(ctx, l2client, tx)
	Require(t, err)

	// do an equivalent eth_call
	msg := ethereum.CallMsg{
		To:   &multicall,
		Data: args,
	}
	outs, err := l2client.CallContract(ctx, msg, nil)
	Require(t, err)

	for i, key := range keys {
		offset := i * 32
		value := common.BytesToHash(outs[offset : offset+32])
		if values[i] != value {
			Fatal(t, "unexpected value in transient storage", i, values[i], value)
		}
		assertStorageAt(t, ctx, l2client, storage, key, stored[i])
		assertStorageAt(t, ctx, l2client, multicall, key, zero)
	}

	validateBlocks(t, 7, jit, builder)
}

func TestProgramMath(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		fastMathTest(t, true, recorderOpt)
	})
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

func TestProgramCalls(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testCalls(t, true, recorderOpt)
	})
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

func TestProgramReturnData(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testReturnData(t, true, recorderOpt)
	})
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

func TestProgramLogs(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testLogs(t, true, false, recorderOpt)
	})
}

func TestProgramLogsWithTracing(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testLogs(t, true, true, recorderOpt)
	})
}

func testLogs(t *testing.T, jit, tracing bool, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithDatabase(rawdb.DBPebble)
	})
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()
	logAddr := deployWasm(t, ctx, auth, l2client, rustFile("log"))
	multiAddr := deployWasm(t, ctx, auth, l2client, rustFile("multicall"))

	type traceLog struct {
		Address common.Address `json:"address"`
		Topics  []common.Hash  `json:"topics"`
		Data    hexutil.Bytes  `json:"data"`
	}
	traceTx := func(tx *types.Transaction) []traceLog {
		type traceLogs struct {
			Logs []traceLog `json:"logs"`
		}
		var trace traceLogs
		traceConfig := map[string]interface{}{
			"tracer": "callTracer",
			"tracerConfig": map[string]interface{}{
				"withLog": true,
			},
		}
		rpc := l2client.Client()
		err := rpc.CallContext(ctx, &trace, "debug_traceTransaction", tx.Hash(), traceConfig)
		Require(t, err)
		return trace.Logs
	}
	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		return receipt
	}
	encode := func(topics []common.Hash, data []byte) []byte {
		args := []byte{byte(len(topics))}
		for _, topic := range topics {
			args = append(args, topic[:]...)
		}
		args = append(args, data...)
		return args
	}
	randBytes := func(min, max uint64) []byte {
		return testhelpers.RandomSlice(testhelpers.RandomUint64(min, max))
	}

	for i := 0; i <= 4; i++ {
		colors.PrintGrey("Emitting ", i, " topics")
		topics := make([]common.Hash, i)
		for j := 0; j < i; j++ {
			topics[j] = testhelpers.RandomHash()
		}
		data := randBytes(0, 48)
		verifyLogTopicsAndData := func(logData []byte, logTopics []common.Hash) {
			if !bytes.Equal(logData, data) {
				Fatal(t, "data mismatch", logData, data)
			}
			if len(logTopics) != len(topics) {
				Fatal(t, "topics mismatch", len(logTopics), len(topics))
			}
			for j := 0; j < i; j++ {
				if logTopics[j] != topics[j] {
					Fatal(t, "topic mismatch", logTopics, topics)
				}
			}
		}

		args := encode(topics, data)
		tx := l2info.PrepareTxTo("Owner", &logAddr, 1e9, nil, args)
		receipt := ensure(tx, l2client.SendTransaction(ctx, tx))

		if len(receipt.Logs) != 1 {
			Fatal(t, "wrong number of logs", len(receipt.Logs))
		}
		log := receipt.Logs[0]
		verifyLogTopicsAndData(log.Data, log.Topics)
		if tracing {
			logs := traceTx(tx)
			if len(logs) != 1 {
				Fatal(t, "wrong number of logs in trace", len(logs))
			}
			log := logs[0]
			verifyLogTopicsAndData(log.Data, log.Topics)
		}
	}

	tooMany := encode([]common.Hash{{}, {}, {}, {}, {}}, []byte{})
	tx := l2info.PrepareTxTo("Owner", &logAddr, 1e9, nil, tooMany)
	Require(t, l2client.SendTransaction(ctx, tx))
	EnsureTxFailed(t, ctx, l2client, tx)

	delegate := argsForMulticall(vm.DELEGATECALL, logAddr, nil, []byte{0x00})
	tx = l2info.PrepareTxTo("Owner", &multiAddr, 1e9, nil, delegate)
	receipt := ensure(tx, l2client.SendTransaction(ctx, tx))
	if receipt.Logs[0].Address != multiAddr {
		Fatal(t, "wrong address", receipt.Logs[0].Address)
	}

	validateBlocks(t, 11, jit, builder)
}

func TestProgramCreate(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testCreate(t, true, recorderOpt)
	})
}

func testCreate(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.execConfig.StylusTarget.AllowOffchainActivation = true
	})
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
		storeAddr := common.BytesToAddress(receipt.Logs[0].Topics[0][:])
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

func TestProgramInfiniteLoopShouldCauseErrOutOfGas(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testInfiniteLoopCausesErrOutOfGas(t, false, recorderOpt)
	})
}

func TestProgramInfiniteLoopShouldCauseErrOutOfGas_Jit(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testInfiniteLoopCausesErrOutOfGas(t, true, recorderOpt)
	})
}

func testInfiniteLoopCausesErrOutOfGas(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	userWasm := deployWasm(t, ctx, auth, l2client, "../crates/prover/test-cases/user.wat")
	// Passing input of size 4 invokes $infinite_loop function that calls the infinite loop
	tx := l2info.PrepareTxTo("Owner", &userWasm, 1000000, nil, make([]byte, 4))
	Require(t, l2client.SendTransaction(ctx, tx))
	receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
	if !strings.Contains(err.Error(), vm.ErrOutOfGas.Error()) {
		t.Fatalf("transaction should have failed with out of gas error but instead failed with: %v", err)
	}

	validateBlocks(t, receipt.BlockNumber.Uint64(), jit, builder)
}

func TestProgramMemory(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testMemory(t, true, recorderOpt)
	})
}

func testMemory(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithDatabase(rawdb.DBPebble)
	})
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
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
	Require(t, err)

	ensure(arbOwner.SetInkPrice(&auth, 1e4))
	ensure(arbOwner.SetMaxBlockGasLimit(&auth, 34000000))
	ensure(arbOwner.SetMaxTxGasLimit(&auth, 34000000))

	memoryAddr := deployWasm(t, ctx, auth, l2client, watFile("memory"))
	multiAddr := deployWasm(t, ctx, auth, l2client, rustFile("multicall"))
	growCallAddr := deployWasm(t, ctx, auth, l2client, watFile("grow/grow-and-call"))
	growFixed := deployWasm(t, ctx, auth, l2client, watFile("grow/fixed"))
	memWrite := deployWasm(t, ctx, auth, l2client, watFile("grow/mem-write"))

	expectFailure := func(to common.Address, data []byte, value *big.Int) {
		t.Helper()
		msg := ethereum.CallMsg{
			To:    &to,
			Value: big.NewInt(0),
			Data:  data,
			Gas:   32000000,
		}
		_, err := l2client.CallContract(ctx, msg, nil)
		if err == nil {
			Fatal(t, "call should have failed")
		}

		// execute onchain for proving's sake
		tx := l2info.PrepareTxTo("Owner", &to, 1e9, value, data)
		Require(t, l2client.SendTransaction(ctx, tx))
		EnsureTxFailed(t, ctx, l2client, tx)
	}

	model := programs.NewMemoryModel(programs.InitialFreePages, programs.InitialPageGas)

	// expand to 128 pages, retract, then expand again to 128.
	//   - multicall takes 1 page to init, and then 1 more at runtime.
	//   - grow-and-call takes 1 page, then grows to the first arg by second arg steps.
	args := argsForMulticall(vm.CALL, memoryAddr, nil, []byte{127, 50})
	args = multicallAppend(args, vm.CALL, memoryAddr, []byte{126, 80})

	tx := l2info.PrepareTxTo("Owner", &multiAddr, 1e9, nil, args)
	receipt := ensure(tx, l2client.SendTransaction(ctx, tx))
	gasCost := receipt.GasUsedForL2()
	memCost := model.GasCost(128, 0, 0) + model.GasCost(126, 2, 128)
	logical := uint64(32000000 + 126*programs.InitialPageGas)
	if !arbmath.WithinRange(gasCost, memCost, memCost+2e5) || !arbmath.WithinRange(gasCost, logical, logical+2e5) {
		Fatal(t, "unexpected cost", gasCost, memCost, logical)
	}

	// check that we'd normally run out of gas
	ensure(arbOwner.SetMaxBlockGasLimit(&auth, 32000000))
	ensure(arbOwner.SetMaxTxGasLimit(&auth, 32000000))
	expectFailure(multiAddr, args, oneEth)

	// check that activation fails when out of memory
	wasm, _ := readWasmFile(t, watFile("grow/grow-120"))
	growHugeAddr := deployContract(t, ctx, auth, l2client, wasm)
	colors.PrintGrey("memory.wat        ", memoryAddr)
	colors.PrintGrey("multicall.rs      ", multiAddr)
	colors.PrintGrey("grow-and-call.wat ", growCallAddr)
	colors.PrintGrey("grow-120.wat      ", growHugeAddr)
	activate, _ := util.NewCallParser(precompilesgen.ArbWasmABI, "activateProgram")
	pack := func(data []byte, err error) []byte {
		Require(t, err)
		return data
	}
	args = arbmath.ConcatByteSlices([]byte{60}, types.ArbWasmAddress[:], pack(activate(growHugeAddr)))
	expectFailure(growCallAddr, args, oneEth) // consumes 64, then tries to compile something 120

	// check that activation then succeeds
	args[0] = 0x00
	tx = l2info.PrepareTxTo("Owner", &growCallAddr, 1e9, oneEth, args)
	receipt = ensure(tx, l2client.SendTransaction(ctx, tx))
	if receipt.GasUsedForL2() < 1659168 {
		Fatal(t, "activation unexpectedly cheap")
	}

	// check footprint can induce a revert
	args = arbmath.ConcatByteSlices([]byte{120}, growCallAddr[:], []byte{0}, common.Address{}.Bytes())
	expectFailure(growCallAddr, args, oneEth)

	// check same call would have succeeded with fewer pages
	args = arbmath.ConcatByteSlices([]byte{119}, growCallAddr[:], []byte{0}, common.Address{}.Bytes())
	tx = l2info.PrepareTxTo("Owner", &growCallAddr, 1e9, nil, args)
	receipt = ensure(tx, l2client.SendTransaction(ctx, tx))
	gasCost = receipt.GasUsedForL2()
	memCost = model.GasCost(127, 0, 0)
	if !arbmath.WithinRange(gasCost, memCost, memCost+1e5) {
		Fatal(t, "unexpected cost", gasCost, memCost)
	}

	// check huge memory footprint
	programMemoryFootprint, err := arbWasm.ProgramMemoryFootprint(nil, growHugeAddr)
	Require(t, err)
	if programMemoryFootprint != 120 {
		Fatal(t, "unexpected memory footprint", programMemoryFootprint)
	}

	// check edge case where memory doesn't require `pay_for_memory_grow`
	tx = l2info.PrepareTxTo("Owner", &growFixed, 1e9, nil, args)
	ensure(tx, l2client.SendTransaction(ctx, tx))

	// check memory boundary conditions
	type Case struct {
		pass bool
		size uint8
		spot uint32
		data uint32
	}
	cases := []Case{
		{true, 0, 0, 0},
		{true, 1, 4, 0},
		{true, 1, 65536, 0},
		{false, 1, 65536, 1}, // 1st byte out of bounds
		{false, 1, 65537, 0}, // 2nd byte out of bounds
		{true, 1, 65535, 1},  // last byte in bounds
		{false, 1, 65535, 2}, // 1st byte over-run
		{true, 2, 131072, 0},
		{false, 2, 131073, 0},
	}
	for _, test := range cases {
		args := []byte{}
		if test.size > 0 {
			args = append(args, test.size)
			args = binary.LittleEndian.AppendUint32(args, test.spot)
			args = binary.LittleEndian.AppendUint32(args, test.data)
		}
		if test.pass {
			tx = l2info.PrepareTxTo("Owner", &memWrite, 1e9, nil, args)
			ensure(tx, l2client.SendTransaction(ctx, tx))
		} else {
			expectFailure(memWrite, args, nil)
		}
	}

	validateBlocks(t, 3, jit, builder)
}

func TestProgramMaxStylusOpenPages(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testMaxStylusOpenPages(t, true, recorderOpt)
	})
}

func TestProgramMaxStylusOpenPagesNative(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testMaxStylusOpenPages(t, false, recorderOpt)
	})
}

func TestProgramMemoryGrowOverflowCompatibilityNative(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testProgramMemoryGrowOverflowCompatibilityNative(t, recorderOpt)
	})
}

func testProgramMemoryGrowOverflowCompatibilityNative(t *testing.T, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithArbOSVersion(params.ArbosVersion_51)
	})
	builder, auth, cleanup := setupProgramTest(t, false, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, l2client)
	Require(t, err)
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
	Require(t, err)
	defer cleanup()

	checkStylusVersion := func(want uint16) {
		t.Helper()
		got, err := arbWasm.StylusVersion(nil)
		Require(t, err)
		if got != want {
			Fatal(t, "unexpected stylus version", "got", got, "want", want)
		}
	}

	runEthCall := func(program common.Address, pages uint32, shouldSucceed bool) {
		t.Helper()
		data := binary.LittleEndian.AppendUint32(nil, pages)
		msg := ethereum.CallMsg{
			To:   &program,
			Gas:  1e9,
			Data: data,
		}
		_, err := l2client.CallContract(ctx, msg, nil)
		if shouldSucceed {
			Require(t, err, "pages", pages)
			return
		}
		if err == nil {
			Fatal(t, "pages", pages, "eth_call should have failed")
		}
	}

	runTx := func(program common.Address, pages uint32, shouldSucceed bool) {
		t.Helper()
		data := binary.LittleEndian.AppendUint32(nil, pages)
		tx := l2info.PrepareTxTo("Owner", &program, 1e9, nil, data)
		Require(t, l2client.SendTransaction(ctx, tx))
		if shouldSucceed {
			_, err := EnsureTxSucceeded(ctx, l2client, tx)
			Require(t, err, "pages", pages)
			return
		}
		EnsureTxFailed(t, ctx, l2client, tx)
	}

	checkStylusVersion(2)
	payForMemoryGrowV2 := deployWasm(t, ctx, auth, l2client, watFile("pay-for-memory-grow"))
	for pages := uint32(0); pages <= (1 << 16); pages++ {
		shouldSucceed := pages <= 127 || pages == (1<<16)
		runEthCall(payForMemoryGrowV2, pages, shouldSucceed)
	}
	runEthCall(payForMemoryGrowV2, (1<<16)+1, true)
	runTx(payForMemoryGrowV2, 1<<16, true)
	runTx(payForMemoryGrowV2, (1<<16)+1, true)

	tx, err := arbOwner.ScheduleArbOSUpgrade(&auth, params.ArbosVersion_59, 0)
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)

	TransferBalance(t, "Owner", "Owner", big.NewInt(1), builder.L2Info, builder.L2.Client, ctx)
	checkArbOSVersion(t, builder.L2, params.ArbosVersion_59, "after ArbOS 59 upgrade")
	checkStylusVersion(3)

	payForMemoryGrowV3 := deployWasm(t, ctx, auth, l2client, watFile("pay-for-memory-grow"))
	runEthCall(payForMemoryGrowV3, 1<<16, false)
	runEthCall(payForMemoryGrowV3, (1<<16)+1, false)
}

func TestProgramMemoryGrowMachineLimit(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testMemoryGrowMachineLimit(t, true, recorderOpt)
	})
}

// testMemoryGrowMachineLimit verifies that both the JIT (wasmer) and the
// prover (arbitrator) agree on the outcome of memory.grow for a range of page
// counts, across Stylus v2 (ArbOS_51) and v3 (ArbOS_59).
//
// memory-grow.wat reads N (u32 LE) from calldata, calls memory.grow(N), and
// returns 0 (tx succeeds) when grow returned a valid page count, or 1 (tx
// reverts) when grow returned -1 (machine ceiling hit).
func testMemoryGrowMachineLimit(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithArbOSVersion(params.ArbosVersion_51)
	})
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	// PageLimit=10 is set for both versions.
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, l2client)
	Require(t, err)
	limitTx, err := arbOwner.SetWasmPageLimit(&auth, 10)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, l2client, limitTx)
	Require(t, err)

	type growCase struct {
		pages         uint32
		shouldSucceed bool
		oog           bool // when !shouldSucceed: OOG if true, machine-ceiling user-revert if false
		desc          string
	}

	// In v2 (ArbOS < 59) the consensus cap is not yet active, so 9, 10, and 11
	// pages all succeed.  The only v2 guard is the machine hard ceiling
	// (MAX_WASM_PAGES=65534) via HeapBound.  grow(1<<16) causes a user revert
	// (memory.grow returns -1, WAT returns 1) — not OOG — because
	// pay_for_memory_grow(65536) truncates to u16=0 and charges nothing.
	v2Cases := []growCase{
		{pages: 8, shouldSucceed: true,
			desc: "PageLimit(10) set but not enforced in v2"},
		{pages: 9, shouldSucceed: true,
			desc: "PageLimit(10) set but not enforced in v2"},
		{pages: 10, shouldSucceed: true,
			desc: "PageLimit(10) set but not enforced in v2"},
		{pages: 50, shouldSucceed: true,
			desc: "PageLimit(10) set but not enforced in v2 (50 > 10 succeeds)"},
		{pages: 1 << 16, shouldSucceed: false,
			desc: "pay_for_memory_grow(65536) truncates to u16=0 (no charge); machine ceiling (65534) enforced by HeapBound"},
		{pages: (1 << 16) + 8, shouldSucceed: false,
			desc: "pay_for_memory_grow truncates to u16 (small charge); machine ceiling (65534) enforced by HeapBound"},
		{pages: (1 << 16) + 9, shouldSucceed: false,
			desc: "pay_for_memory_grow truncates to u16 (small charge); machine ceiling (65534) enforced by HeapBound"},
		{pages: (1 << 16) + 10, shouldSucceed: false,
			desc: "pay_for_memory_grow truncates to u16 (small charge); machine ceiling (65534) enforced by HeapBound"},
		{pages: (1 << 16) + 50, shouldSucceed: false,
			desc: "pay_for_memory_grow truncates to u16=50 (small charge); machine ceiling (65534) enforced by HeapBound"},
	}

	// In v3 (ArbOS >= 59) the same PageLimit=10 becomes a consensus rule.
	// The program starts with 1 initial page open; OOG when (1 + N) > 10.
	// grow(1<<16) OOGs too: pay_for_memory_grow passes the full u32, so the
	// consensus cap fires before memory.grow is reached.
	v3Cases := []growCase{
		{pages: 8, shouldSucceed: true,
			desc: "(1 initial + 8 grown = 9 open) < PageLimit(10)"},
		{pages: 9, shouldSucceed: true,
			desc: "(1 initial + 9 grown = 10 open) = PageLimit(10)"},
		{pages: 10, shouldSucceed: false, oog: true,
			desc: "(1 initial + 10 grown = 11 open) > PageLimit(10), OOG"},
		{pages: 127, shouldSucceed: false, oog: true,
			desc: "(1 initial + 127 grown = 128 open) > PageLimit(10), OOG"},
		{pages: 1 << 16, shouldSucceed: false, oog: true,
			desc: "pay_for_memory_grow passes full u32; 65536 >> PageLimit(10), OOG"},
		{pages: (1 << 16) + 8, shouldSucceed: false, oog: true,
			desc: "pay_for_memory_grow passes full u32; 65536 >> PageLimit(10), OOG"},
		{pages: (1 << 16) + 9, shouldSucceed: false, oog: true,
			desc: "pay_for_memory_grow passes full u32; 65536 >> PageLimit(10), OOG"},
		{pages: (1 << 16) + 10, shouldSucceed: false, oog: true,
			desc: "pay_for_memory_grow passes full u32; 65536 >> PageLimit(10), OOG"},
		{pages: (1 << 16) + 127, shouldSucceed: false, oog: true,
			desc: "pay_for_memory_grow passes full u32; 65536 >> PageLimit(10), OOG"},
	}

	addr := deployWasm(t, ctx, auth, l2client, watFile("memory-grow"))

	sendGrow := func(to *common.Address, n uint32) *types.Transaction {
		t.Helper()
		data := binary.LittleEndian.AppendUint32(nil, n)
		tx := l2info.PrepareTxTo("Owner", to, 1e9, nil, data)
		Require(t, l2client.SendTransaction(ctx, tx))
		return tx
	}

	callGrow := func(to *common.Address, n uint32) error {
		t.Helper()
		data := binary.LittleEndian.AppendUint32(nil, n)
		msg := ethereum.CallMsg{To: to, Gas: 1e9, Data: data}
		_, err := l2client.CallContract(ctx, msg, nil)
		return err
	}

	runCases := func(to *common.Address, cases []growCase) {
		t.Helper()
		for _, tc := range cases {
			callErr := callGrow(to, tc.pages)
			tx := sendGrow(to, tc.pages)
			if tc.shouldSucceed {
				Require(t, callErr, "pages", tc.pages, "desc", tc.desc)
				_, err := EnsureTxSucceeded(ctx, l2client, tx)
				Require(t, err, "pages", tc.pages)
			} else if tc.oog {
				if callErr == nil || !strings.Contains(callErr.Error(), "out of gas") {
					Fatal(t, "expected OOG, got:", callErr, "pages", tc.pages, "desc", tc.desc)
				}
				EnsureTxFailed(t, ctx, l2client, tx)
			} else {
				// machine ceiling: memory.grow returns -1, WAT returns 1 (user revert), not OOG
				if callErr == nil || strings.Contains(callErr.Error(), "out of gas") {
					Fatal(t, "expected user revert (not OOG), got:", callErr, "pages", tc.pages, "desc", tc.desc)
				}
				EnsureTxFailed(t, ctx, l2client, tx)
			}
		}
	}

	runCases(&addr, v2Cases)

	upgradeTx, err := arbOwner.ScheduleArbOSUpgrade(&auth, params.ArbosVersion_59, 0)
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(upgradeTx)
	Require(t, err)
	TransferBalance(t, "Owner", "Owner", big.NewInt(1), l2info, l2client, ctx)
	checkArbOSVersion(t, builder.L2, params.ArbosVersion_59, "after ArbOS 59 upgrade")

	addrV3 := deployWasm(t, ctx, auth, l2client, watFile("memory-grow"))
	runCases(&addrV3, v3Cases)

	validateBlocks(t, 1, jit, builder)
}

func testMaxStylusOpenPages(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	const pageLimit uint16 = 20
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.execConfig.StylusTarget.MaxOpenPages = pageLimit
	})
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	// Deploy mem-write.wat: starts with 0 pages, grows 1 + (arg[0]-1) pages at runtime.
	memWriteAddr := deployWasm(t, ctx, auth, l2client, watFile("grow/mem-write"))

	underLimitArgs := []byte{5}
	overLimitArgs := []byte{30}

	// eth_call: under limit (5 pages) should succeed
	msg := ethereum.CallMsg{
		To:   &memWriteAddr,
		Gas:  32000000,
		Data: underLimitArgs,
	}
	_, err := l2client.CallContract(ctx, msg, nil)
	Require(t, err, "eth_call with pages under limit should succeed")

	// eth_call: over limit (30 pages) should fail with out of gas
	msg.Data = overLimitArgs
	_, err = l2client.CallContract(ctx, msg, nil)
	if err == nil || !strings.Contains(err.Error(), "out of gas") {
		Fatal(t, "eth_call with pages over limit should have failed with 'out of gas', got:", err)
	}

	// On-chain under limit should succeed (test this before over-limit to avoid nonce issues)
	tx := l2info.PrepareTxTo("Owner", &memWriteAddr, 1e9, nil, underLimitArgs)
	Require(t, l2client.SendTransaction(ctx, tx))
	_, err = EnsureTxSucceeded(ctx, l2client, tx)
	Require(t, err, "on-chain tx with pages under limit should succeed")

	// On-chain over limit should fail.
	// FilterTx() causes the sequencer to reject the tx entirely (not included in a block),
	// so SendTransaction itself returns an error rather than producing a failed receipt.
	// We match on state.ErrSeqFilter.Error() (rather than a literal string) so that
	// the test tracks the sentinel if it's ever reworded.
	tx = l2info.PrepareTxTo("Owner", &memWriteAddr, 1e9, nil, overLimitArgs)
	err = l2client.SendTransaction(ctx, tx)
	if err == nil || !strings.Contains(err.Error(), state.ErrSeqFilter.Error()) {
		Fatal(t, "on-chain tx over limit should have been rejected with", state.ErrSeqFilter.Error(), ", got:", err)
	}
}

func TestProgramDelayedInboxPageLimitBypass(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testDelayedInboxPageLimitBypass(t, true, recorderOpt)
	})
}

func TestProgramDelayedInboxPageLimitBypassNative(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testDelayedInboxPageLimitBypass(t, false, recorderOpt)
	})
}

// testDelayedInboxPageLimitBypass verifies that a Stylus call which would
// exceed MaxOpenPages lands on-chain when delivered via the delayed
// inbox (censorship resistance). Delayed-inbox messages cannot be filtered
// post-commitment, so addPages must skip FilterTx for them.
//
// This exercises the wiring in executionengine.createBlockFromNextMessage:
// sequenceDelayedMessageWithBlockMutex passes isDelayedSequencing=true,
// producing a MessageRunContext where IsSequencing() is false, which causes
// addPages to fall through to the exempt branch. If that wiring regresses
// (e.g. back to NewMessageSequencingContext), FilterTx fires inside
// ProduceBlock, block production fails with ErrSeqFilter, the delayed
// message never lands, and EnsureTxSucceeded below times out.
func testDelayedInboxPageLimitBypass(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	const pageLimit uint16 = 20
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.execConfig.StylusTarget.MaxOpenPages = pageLimit
	})
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	defer cleanup()

	// mem-write grows 1 + (arg[0]-1) pages. 21 > 20 so it exceeds the limit,
	// but only by one page so normal-gas execution fits comfortably in 1e9.
	memWriteAddr := deployWasm(t, ctx, auth, builder.L2.Client, watFile("grow/mem-write"))
	overLimitArgs := []byte{21}

	delayedTx := builder.L2Info.PrepareTxTo("Owner", &memWriteAddr, 1e9, nil, overLimitArgs)
	// SendSignedTxViaL1 posts delayedTx to the delayed inbox on L1, advances
	// L1 to trigger delayed-message sequencing on L2, and asserts the L2 tx
	// succeeded. With the fix, it lands and runs normally; without the fix,
	// block production would stall on ErrSeqFilter and this would fail.
	builder.L1.SendSignedTx(t, builder.L2.Client, delayedTx, builder.L1Info)
}

func TestProgramMaxStylusOpenPagesInitialFootprint(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testMaxStylusOpenPagesInitialFootprint(t, true, recorderOpt)
	})
}

func TestProgramMaxStylusOpenPagesInitialFootprintNative(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testMaxStylusOpenPagesInitialFootprint(t, false, recorderOpt)
	})
}

func testMaxStylusOpenPagesInitialFootprint(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	// grow-120.wat has a fixed 120-page initial footprint and does NOT call
	// memory.grow at runtime, so the addPages hostio in api.go never fires.
	// This isolates the CallProgram-entry page-limit check in
	// arbos/programs/programs.go.
	const pageLimit uint16 = 50
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.execConfig.StylusTarget.MaxOpenPages = pageLimit
	})
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	// Activation uses params.PageLimit (default 128) against 0 open pages, so
	// a 120-page footprint deploys successfully; the node-level 50-page
	// MaxOpenPages gate only applies at CallProgram entry.
	fixed120Addr := deployWasm(t, ctx, auth, l2client, watFile("grow/grow-120"))

	// eth_call: 120-page footprint > 50-page limit, off-chain branch → OOG.
	msg := ethereum.CallMsg{
		To:  &fixed120Addr,
		Gas: 32000000,
	}
	_, err := l2client.CallContract(ctx, msg, nil)
	if err == nil || !strings.Contains(err.Error(), "out of gas") {
		Fatal(t, "eth_call with initial footprint over limit should have failed with 'out of gas', got:", err)
	}

	// Sequenced tx: sequencing branch → FilterTx, sequencer rejects before inclusion.
	tx := l2info.PrepareTxTo("Owner", &fixed120Addr, 1e9, nil, nil)
	err = l2client.SendTransaction(ctx, tx)
	if err == nil || !strings.Contains(err.Error(), state.ErrSeqFilter.Error()) {
		Fatal(t, "on-chain tx over limit should have been rejected with", state.ErrSeqFilter.Error(), ", got:", err)
	}
}

func TestProgramMaxStylusOpenPagesInitialFootprintConsensus(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testMaxStylusOpenPagesInitialFootprintConsensus(t, true, recorderOpt)
	})
}

func TestProgramMaxStylusOpenPagesInitialFootprintConsensusNative(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testMaxStylusOpenPagesInitialFootprintConsensus(t, false, recorderOpt)
	})
}

func testMaxStylusOpenPagesInitialFootprintConsensus(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	// Exercises the chain-level consensus cap (StylusParams.PageLimit, ArbOS >= 59)
	// at the CallProgram-entry path. grow-120.wat has a fixed 120-page footprint
	// and no memory.grow, so the addPages hostio never fires. The node-level
	// MaxOpenPages cap is left at its default (0 = disabled), isolating the
	// consensus check.
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithArbOSVersion(params.ArbosVersion_59)
	})
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	// Deploy at the default PageLimit (128); 120-page footprint activates.
	fixed120Addr := deployWasm(t, ctx, auth, l2client, watFile("grow/grow-120"))

	// Lower PageLimit below the footprint via ArbOwner so subsequent calls
	// trip the consensus cap at CallProgram entry.
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, l2client)
	Require(t, err)
	tx, err := arbOwner.SetWasmPageLimit(&auth, 50)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, l2client, tx)
	Require(t, err)

	// eth_call: 120 > 50 → consensus cap OOGs at CallProgram entry.
	msg := ethereum.CallMsg{To: &fixed120Addr, Gas: 32000000}
	_, err = l2client.CallContract(ctx, msg, nil)
	if err == nil || !strings.Contains(err.Error(), "out of gas") {
		Fatal(t, "eth_call over consensus PageLimit should have failed with 'out of gas', got:", err)
	}

	// Sequenced tx: the consensus cap OOGs WITHOUT calling FilterTx, so the
	// sequencer must include the tx and produce a failed receipt (every replay
	// node will reach the same OOG). This is the key behavioral distinction
	// from the node-level MaxOpenPages sequencer path, which does FilterTx and
	// rejects before inclusion.
	tx2 := l2info.PrepareTxTo("Owner", &fixed120Addr, 1e9, nil, nil)
	Require(t, l2client.SendTransaction(ctx, tx2))
	EnsureTxFailed(t, ctx, l2client, tx2)
}

func TestProgramNestedStylusCumulativeFootprint(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testNestedStylusCumulativeFootprint(t, true, recorderOpt)
	})
}

func TestProgramNestedStylusCumulativeFootprintNative(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testNestedStylusCumulativeFootprint(t, false, recorderOpt)
	})
}

// testNestedStylusCumulativeFootprint exercises the CallProgram-entry
// page-limit check on the NESTED path: an outer Stylus program grows
// memory, then calls an inner program whose static footprint alone fits
// under PageLimit but whose cumulative open+footprint does not. Without
// the cumulative check, the inner's static-footprint reservation bypasses
// the addPages hostio and silently breaches the cap. With the fix, the
// inner OOGs at CallProgram entry; outer sees a failed call_contract,
// returns a non-zero user_entrypoint value, and reverts. This test
// targets the consensus cap (StylusParams.PageLimit, ArbOS >= 59), so
// the sequencer includes the tx and it fails on-chain rather than being
// FilterTx'd.
func testNestedStylusCumulativeFootprint(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithArbOSVersion(params.ArbosVersion_59)
	})
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	// Inner: 120-page static footprint, no memory.grow — so the addPages
	// hostio never fires for it.
	innerAddr := deployWasm(t, ctx, auth, l2client, watFile("grow/grow-120"))
	// Outer: grows memory by calldata[0] pages (initial footprint 4), then
	// calls the address at calldata[1..21] with calldata[21:] as inner
	// calldata. See arbitrator/stylus/tests/grow/grow-and-call.wat.
	outerAddr := deployWasm(t, ctx, auth, l2client, watFile("grow/grow-and-call"))

	// Default PageLimit = 128. Outer grows 10 pages → open = 4 + 10 = 14.
	// Inner footprint = 120. Cumulative at inner CallProgram = 134 > 128.
	// Inner calldata length is 0 — grow-120 ignores its input.
	calldata := append([]byte{10}, innerAddr.Bytes()...)

	// eth_call: inner OOGs at CallProgram entry on the consensus path
	// (ArbOS >= 59). call_contract in outer returns non-zero → outer's
	// user_entrypoint returns non-zero → outer reverts. eth_call surfaces
	// "execution reverted" (not "out of gas", because outer is not OOG —
	// only the inner sub-call is).
	msg := ethereum.CallMsg{To: &outerAddr, Gas: 32000000, Data: calldata}
	if _, err := l2client.CallContract(ctx, msg, nil); err == nil || !strings.Contains(err.Error(), "execution reverted") {
		Fatal(t, "nested call exceeding cumulative PageLimit should have reverted, got:", err)
	}

	// Sequenced tx: consensus cap OOGs WITHOUT calling FilterTx, so the
	// sequencer must include the tx and produce a failed receipt.
	tx := l2info.PrepareTxTo("Owner", &outerAddr, 1e9, nil, calldata)
	Require(t, l2client.SendTransaction(ctx, tx))
	EnsureTxFailed(t, ctx, l2client, tx)
}

func TestProgramNestedStylusCumulativeFootprintNodeLevel(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testNestedStylusCumulativeFootprintNodeLevel(t, true, recorderOpt)
	})
}

func TestProgramNestedStylusCumulativeFootprintNodeLevelNative(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testNestedStylusCumulativeFootprintNodeLevel(t, false, recorderOpt)
	})
}

// Same nested-call scenario, but exercises the node-level MaxOpenPages
// cap rather than the consensus cap. In a sequencing runCtx, FilterTx
// fires inside the inner frame, marking the whole tx for exclusion so
// the sequencer rejects it with ErrSeqFilter before inclusion.
func testNestedStylusCumulativeFootprintNodeLevel(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	const pageLimit uint16 = 128
	// The consensus cumulative-pages cap (ArbOS >= 59) would
	// OOG at CallProgram entry WITHOUT calling FilterTx and pre-empt the
	// node-level MaxOpenPages path this test is designed to exercise.
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithArbOSVersion(params.ArbosVersion_51)
		b.execConfig.StylusTarget.MaxOpenPages = pageLimit
	})
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	innerAddr := deployWasm(t, ctx, auth, l2client, watFile("grow/grow-120"))
	outerAddr := deployWasm(t, ctx, auth, l2client, watFile("grow/grow-and-call"))

	// Outer grows 10 pages → open = 14. Inner footprint = 120. Cumulative
	// = 134 > 128. Inner calldata length is 0.
	calldata := append([]byte{10}, innerAddr.Bytes()...)

	// Sequenced tx: inner's CallProgram-entry check sees cumulative 134
	// in a sequencing runCtx → FilterTx + OOG. The whole tx is dropped.
	tx := l2info.PrepareTxTo("Owner", &outerAddr, 1e9, nil, calldata)
	err := l2client.SendTransaction(ctx, tx)
	if err == nil || !strings.Contains(err.Error(), state.ErrSeqFilter.Error()) {
		Fatal(t, "sequenced tx exceeding cumulative MaxOpenPages should have been filtered, got:", err)
	}
}

func TestProgramActivateFails(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testActivateFails(t, true, recorderOpt)
	})
}

func testActivateFails(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithDatabase(rawdb.DBPebble)
		b.execConfig.StylusTarget.AllowOffchainActivation = true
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

func TestProgramSdkStorage(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testSdkStorage(t, true, recorderOpt)
	})
}

func testSdkStorage(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	rust := deployWasm(t, ctx, auth, l2client, rustFile("sdk-storage"))

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		return receipt
	}

	solidity, tx, mock, err := localgen.DeploySdkStorage(&auth, l2client)
	ensure(tx, err)
	tx, err = mock.Populate(&auth)
	receipt := ensure(tx, err)
	solCost := receipt.GasUsedForL2()

	tx = l2info.PrepareTxTo("Owner", &rust, 1e9, nil, tx.Data())
	receipt = ensure(tx, l2client.SendTransaction(ctx, tx))
	rustCost := receipt.GasUsedForL2()

	check := func() {
		colors.PrintBlue("rust ", rustCost, " sol ", solCost)

		// ensure txes are sequenced before checking state
		waitForSequencer(t, builder, receipt.BlockNumber.Uint64())

		bc := builder.L2.ExecNode.Backend.ArbInterface().BlockChain()
		statedb, err := bc.State()
		Require(t, err)

		solTrie := statedb.GetStorageRoot(solidity)
		rustTrie := statedb.GetStorageRoot(rust)
		if solTrie != rustTrie {
			Fatal(t, solTrie, rustTrie)
		}
	}

	check()

	colors.PrintBlue("checking removal")
	tx, err = mock.Remove(&auth)
	receipt = ensure(tx, err)
	solCost = receipt.GasUsedForL2()

	tx = l2info.PrepareTxTo("Owner", &rust, 1e9, nil, tx.Data())
	receipt = ensure(tx, l2client.SendTransaction(ctx, tx))
	rustCost = receipt.GasUsedForL2()
	check()
}

func TestStylusPrecompileMethodsSimple(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true).WithDatabase(rawdb.DBPebble)
	cleanup := builder.Build(t)
	defer cleanup()

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	Require(t, err)
	arbDebug, err := precompilesgen.NewArbDebug(types.ArbDebugAddress, builder.L2.Client)
	Require(t, err)
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, builder.L2.Client)
	Require(t, err)

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, builder.L2.Client, tx)
		Require(t, err)
		return receipt
	}

	ownerAuth := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	ensure(arbDebug.BecomeChainOwner(&ownerAuth))

	wasm, _ := readWasmFile(t, rustFile("keccak"))
	programAddress := deployContract(t, ctx, ownerAuth, builder.L2.Client, wasm)

	activateAuth := ownerAuth
	activateAuth.Value = oneEth
	activateAuth.GasLimit = 32000000 // skip gas estimation
	ensure(arbWasm.ActivateProgram(&activateAuth, programAddress))

	expectedExpiryDays := uint16(1)
	ensure(arbOwner.SetWasmExpiryDays(&ownerAuth, expectedExpiryDays))
	ed, err := arbWasm.ExpiryDays(nil)
	Require(t, err)
	if ed != expectedExpiryDays {
		t.Errorf("ExpiryDays from arbWasm precompile didnt match the value set by arbowner. have: %d, want: %d", ed, expectedExpiryDays)
	}
	ptl, err := arbWasm.ProgramTimeLeft(nil, programAddress)
	Require(t, err)
	expectedExpirySeconds := (uint64(expectedExpiryDays) * 24 * 3600)
	// ProgramTimeLeft returns time in seconds to expiry and the current ExpiryDays is set to 1 day
	// We expect the lag of 3600 seconds to exist because program.activatedAt uses hoursSinceArbitrum that
	// rounds down (the current time since ArbitrumStartTime in hours)/3600
	if expectedExpirySeconds-ptl > 3600 {
		t.Errorf("ProgramTimeLeft from arbWasm precompile returned value lesser than expected. %d <= want <= %d, have: %d", expectedExpirySeconds-3600, expectedExpirySeconds, ptl)
	}

	ensure(arbOwner.SetWasmBlockCacheSize(&ownerAuth, 100))
	bcs, err := arbWasm.BlockCacheSize(nil)
	Require(t, err)
	if bcs != 100 {
		t.Errorf("BlockCacheSize from arbWasm precompile didnt match the value set by arbowner. have: %d, want: %d", bcs, 100)
	}

	ensure(arbOwner.SetWasmFreePages(&ownerAuth, 3))
	fp, err := arbWasm.FreePages(nil)
	Require(t, err)
	if fp != 3 {
		t.Errorf("FreePages from arbWasm precompile didnt match the value set by arbowner. have: %d, want: %d", fp, 3)
	}

	ensure(arbOwner.SetWasmInitCostScalar(&ownerAuth, uint64(4)))
	ics, err := arbWasm.InitCostScalar(nil)
	Require(t, err)
	if ics != uint64(4) {
		t.Errorf("InitCostScalar from arbWasm precompile didnt match the value set by arbowner. have: %d, want: %d", ics, 4)
	}

	ensure(arbOwner.SetInkPrice(&ownerAuth, uint32(5)))
	ip, err := arbWasm.InkPrice(nil)
	Require(t, err)
	if ip != uint32(5) {
		t.Errorf("InkPrice from arbWasm precompile didnt match the value set by arbowner. have: %d, want: %d", ip, 5)
	}

	ensure(arbOwner.SetWasmKeepaliveDays(&ownerAuth, 0))
	kad, err := arbWasm.KeepaliveDays(nil)
	Require(t, err)
	if kad != 0 {
		t.Errorf("KeepaliveDays from arbWasm precompile didnt match the value set by arbowner. have: %d, want: 0", kad)
	}

	ensure(arbOwner.SetWasmMaxStackDepth(&ownerAuth, uint32(6)))
	msd, err := arbWasm.MaxStackDepth(nil)
	Require(t, err)
	if msd != uint32(6) {
		t.Errorf("MaxStackDepth from arbWasm precompile didnt match the value set by arbowner. have: %d, want: %d", msd, 6)
	}

	// Setting low values of gas and cached parameters ensures when MinInitGas is called on ArbWasm precompile,
	// the returned values would be programs.MinInitGasUnits and programs.MinCachedGasUnits
	ensure(arbOwner.SetWasmMinInitGas(&ownerAuth, 1, 1))
	mig, err := arbWasm.MinInitGas(nil)
	Require(t, err)
	if mig.Gas != programs.MinInitGasUnits {
		t.Errorf("MinInitGas from arbWasm precompile didnt match the Gas value set by arbowner. have: %d, want: %d", mig.Gas, programs.MinInitGasUnits)
	}
	if mig.Cached != programs.MinCachedGasUnits {
		t.Errorf("MinInitGas from arbWasm precompile didnt match the Cached value set by arbowner. have: %d, want: %d", mig.Cached, programs.MinCachedGasUnits)
	}

	ensure(arbOwner.SetWasmPageGas(&ownerAuth, 7))
	pg, err := arbWasm.PageGas(nil)
	Require(t, err)
	if pg != 7 {
		t.Errorf("PageGas from arbWasm precompile didnt match the value set by arbowner. have: %d, want: %d", pg, 7)
	}

	ensure(arbOwner.SetWasmPageLimit(&ownerAuth, 8))
	pl, err := arbWasm.PageLimit(nil)
	Require(t, err)
	if pl != 8 {
		t.Errorf("PageLimit from arbWasm precompile didnt match the value set by arbowner. have: %d, want: %d", pl, 8)
	}

	// pageramp currently is initialPageRamp = 620674314 value in programs package
	_, err = arbWasm.PageRamp(nil)
	Require(t, err)

	codehash := crypto.Keccak256Hash(wasm)
	cas, err := arbWasm.CodehashAsmSize(nil, codehash)
	Require(t, err)
	if cas == 0 {
		t.Error("CodehashAsmSize from arbWasm precompile returned 0 value")
	}
	// Since ArbOwner has set wasm KeepaliveDays to 0, it enables us to do this, though this shouldn't have any effect
	codehashKeepaliveAuth := ownerAuth
	codehashKeepaliveAuth.Value = oneEth
	ensure(arbWasm.CodehashKeepalive(&codehashKeepaliveAuth, codehash))
}

func TestProgramActivationLogs(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testProgramActivationLogs(t, recorderOpt)
	})
}

func testProgramActivationLogs(t *testing.T, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, true, builderOpts...)
	l2client := builder.L2.Client
	ctx := builder.ctx
	defer cleanup()

	wasm, _ := readWasmFile(t, watFile("memory"))
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
	Require(t, err)

	nolimitAuth := auth
	nolimitAuth.GasLimit = 32000000

	programAddress := deployContract(t, ctx, nolimitAuth, l2client, wasm)

	auth.Value = oneEth
	auth.GasLimit = 32000000 // skip gas estimation
	tx, err := arbWasm.ActivateProgram(&auth, programAddress)
	Require(t, err)
	receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
	Require(t, err)

	if len(receipt.Logs) != 1 {
		Fatal(t, "expected 1 log while activating, got ", len(receipt.Logs))
	}
	log, err := arbWasm.ParseProgramActivated(*receipt.Logs[0])
	if err != nil {
		Fatal(t, "parsing activated log: ", err)
	}
	if log.Version == 0 {
		Fatal(t, "activated program with version 0")
	}
	if log.Program != programAddress {
		Fatal(t, "unexpected program in activation log: ", log.Program)
	}
	if crypto.Keccak256Hash(wasm) != log.Codehash {
		Fatal(t, "unexpected codehash in activation log: ", log.Codehash)
	}
}

func TestProgramEarlyExit(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testEarlyExit(t, true, recorderOpt)
	})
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

func TestProgramCacheManager(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testProgramCacheManager(t, recorderOpt)
	})
}

func testProgramCacheManager(t *testing.T, builderOpts ...func(*NodeBuilder)) {
	builder, ownerAuth, cleanup := setupProgramTest(t, true, builderOpts...)
	ctx := builder.ctx
	l2client := builder.L2.Client
	l2info := builder.L2Info
	defer cleanup()

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		return receipt
	}
	denytx := func(tx *types.Transaction, err error) {
		t.Helper()
		Require(t, err)
		signer := types.LatestSignerForChainID(tx.ChainId())
		from, err := signer.Sender(tx)
		Require(t, err)
		msg := ethereum.CallMsg{
			To:    tx.To(),
			Value: big.NewInt(0),
			Data:  tx.Data(),
			From:  from,
		}
		_, err = l2client.CallContract(ctx, msg, nil)
		if err == nil {
			Fatal(t, "call should have failed")
		}
	}
	assert := func(cond bool, err error, msg ...interface{}) {
		t.Helper()
		Require(t, err)
		if !cond {
			Fatal(t, msg...)
		}
	}

	// precompiles we plan to use
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, builder.L2.Client)
	Require(t, err)
	arbWasmCache, err := precompilesgen.NewArbWasmCache(types.ArbWasmCacheAddress, builder.L2.Client)
	Require(t, err)
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	Require(t, err)
	ensure(arbOwner.SetInkPrice(&ownerAuth, 10_000))
	parseLog := logParser[precompilesgen.ArbWasmCacheUpdateProgramCache](t, precompilesgen.ArbWasmCacheABI, "UpdateProgramCache")

	// fund a user account we'll use to probe access-restricted methods
	l2info.GenerateAccount("Anyone")
	userAuth := l2info.GetDefaultTransactOpts("Anyone", ctx)
	userAuth.GasLimit = 3e6
	TransferBalance(t, "Owner", "Anyone", arbmath.BigMulByUint(oneEth, 32), l2info, l2client, ctx)

	// deploy without activating a wasm
	wasm, _ := readWasmFile(t, rustFile("keccak"))
	program := deployContract(t, ctx, userAuth, l2client, wasm)
	codehash := crypto.Keccak256Hash(wasm)

	// try to manage the cache without authorization
	manager, tx, mock, err := localgen.DeploySimpleCacheManager(&ownerAuth, l2client)
	ensure(tx, err)
	denytx(mock.CacheProgram(&userAuth, program))
	denytx(mock.EvictProgram(&userAuth, program))

	// check non-membership
	isManager, err := arbWasmCache.IsCacheManager(nil, manager)
	assert(!isManager, err)

	// authorize the manager
	ensure(arbOwner.AddWasmCacheManager(&ownerAuth, manager))
	assert(arbWasmCache.IsCacheManager(nil, manager))
	all, err := arbWasmCache.AllCacheManagers(nil)
	assert(len(all) == 1 && all[0] == manager, err)

	// try to cache something inactive
	denytx(mock.CacheProgram(&userAuth, program))
	ensure(mock.EvictProgram(&userAuth, program))
	denytx(mock.CacheProgram(&userAuth, testhelpers.RandomAddress()))
	ensure(mock.EvictProgram(&userAuth, testhelpers.RandomAddress()))

	// cache the active program
	activateWasm(t, ctx, userAuth, l2client, program, "keccak")
	ensure(mock.CacheProgram(&userAuth, program))
	assert(arbWasmCache.CodehashIsCached(nil, codehash))

	// compare gas costs
	keccak := func() uint64 {
		tx := l2info.PrepareTxTo("Owner", &program, 1e9, nil, []byte{0x00})
		return ensure(tx, l2client.SendTransaction(ctx, tx)).GasUsedForL2()
	}
	ensure(mock.EvictProgram(&userAuth, program))
	miss := keccak()
	ensure(mock.CacheProgram(&userAuth, program))
	hits := keccak()
	cost, err := arbWasm.ProgramInitGas(nil, program)
	assert(hits-cost.GasWhenCached == miss-cost.Gas, err)

	// check logs
	empty := len(ensure(mock.CacheProgram(&userAuth, program)).Logs)
	evict := parseLog(ensure(mock.EvictProgram(&userAuth, program)).Logs[0])
	cache := parseLog(ensure(mock.CacheProgram(&userAuth, program)).Logs[0])
	assert(empty == 0 && evict.Manager == manager && !evict.Cached && cache.Codehash == codehash && cache.Cached, nil)

	// check ownership
	assert(arbOwner.IsChainOwner(nil, ownerAuth.From))
	ensure(arbWasmCache.EvictCodehash(&ownerAuth, codehash))
	ensure(arbWasmCache.CacheProgram(&ownerAuth, program))

	// de-authorize manager
	ensure(arbOwner.RemoveWasmCacheManager(&ownerAuth, manager))
	denytx(mock.EvictProgram(&userAuth, program))
	assert(arbWasmCache.CodehashIsCached(nil, codehash))
	all, err = arbWasmCache.AllCacheManagers(nil)
	assert(len(all) == 0, err)
}

func testReturnDataCost(t *testing.T, arbosVersion uint64, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) { b.WithArbOSVersion(arbosVersion) })
	builder, auth, cleanup := setupProgramTest(t, false, builderOpts...)
	ctx := builder.ctx
	l2client := builder.L2.Client
	defer cleanup()

	// use a consistent ink price
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, l2client)
	Require(t, err)
	tx, err := arbOwner.SetInkPrice(&auth, 10000)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, builder.L2.Client, tx)
	Require(t, err)

	returnSize := big.NewInt(1024 * 1024) // 1MiB
	returnSizeBytes := arbmath.U256Bytes(returnSize)

	testCall := func(to common.Address) uint64 {
		msg := ethereum.CallMsg{
			To:             &to,
			Data:           returnSizeBytes,
			SkipL1Charging: true,
		}
		ret, err := l2client.CallContract(ctx, msg, nil)
		Require(t, err)

		if !arbmath.BigEquals(big.NewInt(int64(len(ret))), returnSize) {
			Fatal(t, "unexpected return length", len(ret), "expected", returnSize)
		}

		gas, err := l2client.EstimateGas(ctx, msg)
		Require(t, err)

		return gas
	}

	stylusReturnSizeAddr := deployWasm(t, ctx, auth, l2client, watFile("return-size"))

	stylusGas := testCall(stylusReturnSizeAddr)

	// PUSH32 [returnSizeBytes]
	evmBytecode := append([]byte{0x7F}, returnSizeBytes...)
	// PUSH0 RETURN
	evmBytecode = append(evmBytecode, 0x5F, 0xF3)
	evmReturnSizeAddr := deployContract(t, ctx, auth, l2client, evmBytecode)

	evmGas := testCall(evmReturnSizeAddr)

	colors.PrintGrey(fmt.Sprintf("arbosVersion=%v stylusGas=%v evmGas=%v", arbosVersion, stylusGas, evmGas))
	// a bit of gas difference is expected due to EVM PUSH32 and PUSH0 cost (in practice this is 5 gas)
	similarGas := math.Abs(float64(stylusGas)-float64(evmGas)) <= 100
	if arbosVersion >= params.ArbosVersion_StylusFixes {
		if !similarGas {
			Fatal(t, "unexpected gas difference for return data: stylus", stylusGas, ", evm", evmGas)
		}
	} else if similarGas {
		Fatal(t, "gas unexpectedly similar for return data: stylus", stylusGas, ", evm", evmGas)
	}
}

func TestReturnDataCost(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testReturnDataCost(t, params.ArbosVersion_StylusFixes, recorderOpt)
	})
}

func TestReturnDataCost_StylusFixes(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testReturnDataCost(t, params.ArbosVersion_StylusFixes, recorderOpt)
	})
}

func setupProgramTest(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) (
	*NodeBuilder, bind.TransactOpts, func(),
) {
	return setupProgramTestWithScheme(t, jit, "", builderOpts...)
}

func setupProgramTestWithScheme(t *testing.T, jit bool, stateScheme string, builderOpts ...func(*NodeBuilder)) (
	*NodeBuilder, bind.TransactOpts, func(),
) {
	ctx, cancel := context.WithCancel(context.Background())

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true)

	for _, opt := range builderOpts {
		opt(builder)
	}

	if stateScheme == "" {
		stateScheme = rawdb.HashScheme
		if builder.execConfig.RecordingDatabase.Mode == gethexec.BlockRecorderModeChainTip {
			stateScheme = builder.defaultStateScheme
		}
	}
	if stateScheme != "" {
		builder.RequireScheme(t, stateScheme)
	}
	builder.nodeConfig.BlockValidator.Enable = false
	builder.nodeConfig.Staker.Enable = true
	builder.nodeConfig.BatchPoster.Enable = true
	builder.nodeConfig.ParentChainReader.Enable = true
	builder.nodeConfig.ParentChainReader.OldHeaderTimeout = 10 * time.Minute

	valConf := valnode.TestValidationConfig
	valConf.UseJit = jit
	_, valStack := createTestValidationNode(t, ctx, &valConf)
	configByValidationNode(builder.nodeConfig, valStack)

	builder.execConfig.Sequencer.MaxRevertGasReject = 0

	// Increase call timeout to 30 seconds to avoid flaky CI
	builder.execConfig.RPC.RPCEVMTimeout = 30 * time.Second

	builderCleanup := builder.Build(t)

	cleanup := func() {
		builderCleanup()
		cancel()
	}

	auth := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	Require(t, err)
	arbDebug, err := precompilesgen.NewArbDebug(types.ArbDebugAddress, builder.L2.Client)
	Require(t, err)

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, builder.L2.Client, tx)
		Require(t, err)
		return receipt
	}

	// Set random pricing params
	inkPrice := testhelpers.RandomUint32(1, 20000) // evm to ink
	colors.PrintGrey(fmt.Sprintf("ink price=%d", inkPrice))

	ensure(arbDebug.BecomeChainOwner(&auth))
	ensure(arbOwner.SetInkPrice(&auth, inkPrice))
	return builder, auth, cleanup
}

func readWasmFile(t *testing.T, file string) ([]byte, []byte) {
	t.Helper()
	name := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	source, err := os.ReadFile(file)
	Require(t, err)

	// chose a random dictionary for testing, but keep the same files consistent
	// #nosec G115
	randDict := arbcompress.Dictionary((len(file) + len(t.Name())) % 2)

	wasmSource, err := programs.Wat2Wasm(source)
	Require(t, err)
	wasm, err := arbcompress.Compress(wasmSource, arbcompress.LEVEL_WELL, randDict)
	Require(t, err)

	toKb := func(data []byte) float64 { return float64(len(data)) / 1024.0 }
	colors.PrintGrey(fmt.Sprintf("%v: len %.2fK vs %.2fK", name, toKb(wasm), toKb(wasmSource)))

	wasm = append(state.NewStylusPrefix(byte(randDict)), wasm...)
	return wasm, wasmSource
}

func deployWasm(
	t *testing.T, ctx context.Context, auth bind.TransactOpts, l2client *ethclient.Client, file string,
) common.Address {
	name := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	wasm, _ := readWasmFile(t, file)
	auth.GasLimit = 32000000 // skip gas estimation
	program := deployContract(t, ctx, auth, l2client, wasm)
	colors.PrintGrey(name, ": deployed to ", program.Hex())
	activateWasm(t, ctx, auth, l2client, program, name)
	return program
}

func activateWasm(
	t *testing.T,
	ctx context.Context,
	auth bind.TransactOpts,
	l2client *ethclient.Client,
	program common.Address,
	name string,
) {
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
	Require(t, err)

	timed(t, "activate "+name, func() {
		auth.Value = oneEth
		// Explicit gas limit skips estimation, which a node only serves with
		// execution.stylus-target.allow-offchain-activation.
		auth.GasLimit = 32_000_000
		tx, err := arbWasm.ActivateProgram(&auth, program)
		Require(t, err)
		_, err = EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
	})
}

func argsForStorageRead(key common.Hash) []byte {
	args := []byte{0x00}
	args = append(args, key[:]...)
	return args
}

func argsForStorageWrite(key, value common.Hash) []byte {
	args := []byte{0x01}
	args = append(args, key[:]...)
	args = append(args, value[:]...)
	return args
}

func argsForMulticall(opcode vm.OpCode, address common.Address, value *big.Int, calldata []byte) []byte {
	kinds := make(map[vm.OpCode]byte)
	kinds[vm.CALL] = 0x00
	kinds[vm.DELEGATECALL] = 0x01
	kinds[vm.STATICCALL] = 0x02

	args := []byte{0x01}
	length := 21 + len(calldata)
	if opcode == vm.CALL {
		length += 32
	}
	// #nosec G115
	args = append(args, arbmath.Uint32ToBytes(uint32(length))...)
	args = append(args, kinds[opcode])
	if opcode == vm.CALL {
		if value == nil {
			value = common.Big0
		}
		args = append(args, common.BigToHash(value).Bytes()...)
	}
	args = append(args, address.Bytes()...)
	args = append(args, calldata...)
	return args
}

func multicallAppend(calls []byte, opcode vm.OpCode, address common.Address, inner []byte) []byte {
	calls[0] += 1 // add another call
	calls = append(calls, argsForMulticall(opcode, address, nil, inner)[1:]...)
	return calls
}

func multicallEmptyArgs() []byte {
	return []byte{0} // number of actions
}

func multicallAppendStore(args []byte, key, value common.Hash, emitLog bool, notFlush bool) []byte {
	var action byte = 0x10
	if emitLog {
		action |= 0x08
	}
	if notFlush {
		action |= 0x02
	}
	args[0] += 1
	args = binary.BigEndian.AppendUint32(args, 1+64) // length
	args = append(args, action)
	args = append(args, key.Bytes()...)
	args = append(args, value.Bytes()...)
	return args
}

func multicallAppendLoad(args []byte, key common.Hash, emitLog bool) []byte {
	var action byte = 0x11
	if emitLog {
		action |= 0x08
	}
	args[0] += 1
	args = binary.BigEndian.AppendUint32(args, 1+32) // length
	args = append(args, action)
	args = append(args, key.Bytes()...)
	return args
}

func multicallAppendClearCache(args []byte) []byte {
	var action byte = 0x20
	args[0] += 1
	args = binary.BigEndian.AppendUint32(args, 1) // length
	args = append(args, action)
	return args
}

func assertStorageAt(
	t *testing.T, ctx context.Context, l2client *ethclient.Client, contract common.Address, key, value common.Hash,
) {
	t.Helper()
	storedBytes, err := l2client.StorageAt(ctx, contract, key, nil)
	Require(t, err)
	storedValue := common.BytesToHash(storedBytes)
	if value != storedValue {
		Fatal(t, "wrong value", value, storedValue)
	}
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

func rustFile(name string) string {
	return fmt.Sprintf("../crates/stylus/tests/target/wasm32-unknown-unknown/release/%v.wasm", name)
}

func watFile(name string) string {
	return fmt.Sprintf("../crates/stylus/tests/%v.wat", name)
}

func waitForSequencer(t *testing.T, builder *NodeBuilder, block uint64) {
	t.Helper()
	msgIndex, err := arbutil.BlockNumberToMessageIndex(block, 0)
	Require(t, err)
	msgCount := msgIndex + 1
	doUntil(t, 20*time.Millisecond, 500, func() bool {
		batchCount, err := builder.L2.ConsensusNode.GetParentChainDataSource().GetBatchCount()
		Require(t, err)
		if batchCount == 0 {
			return false
		}
		meta, err := builder.L2.ConsensusNode.GetParentChainDataSource().GetBatchMetadata(batchCount - 1)
		Require(t, err)
		msgExecuted, err := builder.L2.ExecNode.ExecEngine.HeadMessageIndex()
		Require(t, err)
		return msgExecuted+1 >= msgCount && meta.MessageCount >= msgCount
	})
}

func timed(t *testing.T, message string, lambda func()) {
	t.Helper()
	now := time.Now()
	lambda()
	passed := time.Since(now)
	colors.PrintGrey("Time to ", message, ": ", passed.String())
}

func formatTime(duration time.Duration) string {
	span := float64(duration.Nanoseconds())
	unit := 0
	units := []string{"ns", "μs", "ms", "s", "min", "h", "d", "w", "mo", "yr", "dec", "cent", "mill", "eon"}
	scale := []float64{1000., 1000., 1000., 60., 60., 24., 7., 4.34, 12., 10., 10., 10., 1000000.}
	for span >= scale[unit] && unit < len(scale) {
		span /= scale[unit]
		unit += 1
	}
	return fmt.Sprintf("%.2f%s", span, units[unit])
}

func testWasmRecreate(t *testing.T, builder *NodeBuilder, targetsBefore, targetsAfter []string, numModules int, removeWasmDBBetween bool, storeTx, loadTx *types.Transaction, want []byte, databaseEngine string) {
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client

	// do an onchain call - store value
	Require(t, l2client.SendTransaction(ctx, storeTx))
	_, err := EnsureTxSucceeded(ctx, l2client, storeTx)
	Require(t, err)

	testDir := t.TempDir()
	nodeBStack := testhelpers.CreateStackConfigForTest(testDir)
	nodeBStack.DBEngine = databaseEngine
	nodeBExecConfigBefore := *builder.execConfig
	nodeBExecConfigBefore.StylusTarget.ExtraArchs = targetsBefore
	nodeB, cleanupB := builder.Build2ndNode(t, &SecondNodeParams{stackConfig: nodeBStack, execConfig: &nodeBExecConfigBefore})

	_, err = EnsureTxSucceeded(ctx, nodeB.Client, storeTx)
	Require(t, err)

	// make sure reading 2nd value succeeds from 2nd node
	result, err := arbutil.SendTxAsCall(ctx, nodeB.Client, loadTx, l2info.GetAddress("Owner"), nil, true)
	Require(t, err)
	if !bytes.Equal(result, want) {
		t.Fatalf("got wrong value, got %x, want %x", result, want)
	}
	wasmDB := nodeB.ExecNode.Backend.ArbInterface().BlockChain().WasmStore()
	checkWasmStoreContent(t, wasmDB, nodeBExecConfigBefore.StylusTarget.WasmTargets(), numModules)
	// close nodeB
	cleanupB()

	wasmPath := filepath.Join(testDir, nodeBStack.Name, "wasm")
	if removeWasmDBBetween {
		// remove wasm dir of nodeB
		dirContents, err := os.ReadDir(wasmPath)
		Require(t, err)
		if len(dirContents) == 0 {
			Fatal(t, "not contents found before delete")
		}
		os.RemoveAll(wasmPath)
	}

	// recreate nodeB - using same source dir (wasm deleted)
	nodeBExecConfigAfter := *builder.execConfig
	nodeBExecConfigAfter.StylusTarget.ExtraArchs = targetsAfter
	nodeB, cleanupB = builder.Build2ndNode(t, &SecondNodeParams{stackConfig: nodeBStack, execConfig: &nodeBExecConfigAfter})

	// test nodeB - sees existing transaction
	_, err = EnsureTxSucceeded(ctx, nodeB.Client, storeTx)
	Require(t, err)

	// test nodeB - answers eth_call (requires reloading wasm)
	result, err = arbutil.SendTxAsCall(ctx, nodeB.Client, loadTx, l2info.GetAddress("Owner"), nil, true)
	Require(t, err)
	if !bytes.Equal(result, want) {
		t.Fatalf("got wrong value, got %x, want %x", result, want)
	}

	// send new tx (requires wasm) and check nodeB sees it as well
	Require(t, l2client.SendTransaction(ctx, loadTx))

	_, err = EnsureTxSucceeded(ctx, l2client, loadTx)
	Require(t, err)

	_, err = EnsureTxSucceeded(ctx, nodeB.Client, loadTx)
	Require(t, err)

	wasmDB = nodeB.ExecNode.Backend.ArbInterface().BlockChain().WasmStore()
	checkWasmStoreContent(t, wasmDB, nodeBExecConfigAfter.StylusTarget.WasmTargets(), numModules)

	cleanupB()
	dirContents, err := os.ReadDir(wasmPath)
	Require(t, err)
	if len(dirContents) == 0 {
		Fatal(t, "no contents found before delete")
	}
	os.RemoveAll(wasmPath)
}

func TestWasmRecreate(t *testing.T) {
	testCases := []struct {
		name                string
		removeWasmDBBetween bool
		targetsBefore       []string
		targetsAfter        []string
	}{
		{
			name:                "with local target only with wasmdb removal",
			removeWasmDBBetween: true,
			targetsBefore:       localTargetOnly,
			targetsAfter:        localTargetOnly,
		},
		{
			name:                "with local target only without wasmdb removal",
			removeWasmDBBetween: false,
			targetsBefore:       localTargetOnly,
			targetsAfter:        localTargetOnly,
		},
		{
			name:                "with all targets with wasmdb removal",
			removeWasmDBBetween: true,
			targetsBefore:       allWasmTargets,
			targetsAfter:        allWasmTargets,
		},
		{
			name:                "with all targets without wasmdb removal",
			removeWasmDBBetween: false,
			targetsBefore:       allWasmTargets,
			targetsAfter:        allWasmTargets,
		},
		{
			name:                "more targets to recreate with wasmdb removal",
			removeWasmDBBetween: true,
			targetsBefore:       localTargetOnly,
			targetsAfter:        allWasmTargets,
		},
		{
			name:                "more targets to recreate without wasmdb removal",
			removeWasmDBBetween: false,
			targetsBefore:       localTargetOnly,
			targetsAfter:        allWasmTargets,
		},
		{
			name:                "less targets to recreate with wasmdb removal",
			removeWasmDBBetween: true,
			targetsBefore:       allWasmTargets,
			targetsAfter:        localTargetOnly,
		},
		{
			name:                "less targets to recreate without wasmdb removal",
			removeWasmDBBetween: false,
			targetsBefore:       allWasmTargets,
			targetsAfter:        localTargetOnly,
		},
	}
	databaseEngine := rawdb.DBPebble
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
				testWasmRecreateWithCall(t, tc.targetsBefore, tc.targetsAfter, tc.removeWasmDBBetween, databaseEngine, recorderOpt)
			})
		})
		t.Run(tc.name+" with delegate call", func(t *testing.T) {
			testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
				testWasmRecreateWithDelegatecall(t, tc.targetsBefore, tc.targetsAfter, tc.removeWasmDBBetween, databaseEngine, recorderOpt)
			})
		})
	}
}

func testWasmRecreateWithCall(t *testing.T, _targetsBefore, _targetsAfter []string, _removeWasmDBBetween bool, databaseEngine string, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithDatabase(rawdb.DBPebble)
	})
	builder, auth, cleanup := setupProgramTest(t, true, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	storage := deployWasm(t, ctx, auth, l2client, rustFile("storage"))

	zero := common.Hash{}
	val := common.HexToHash("0x121233445566")

	storeTx := l2info.PrepareTxTo("Owner", &storage, l2info.TransferGas, nil, argsForStorageWrite(zero, val))
	loadTx := l2info.PrepareTxTo("Owner", &storage, l2info.TransferGas, nil, argsForStorageRead(zero))

	testWasmRecreate(t, builder, localTargetOnly, allWasmTargets, 1, false, storeTx, loadTx, val[:], databaseEngine)
}

func testWasmRecreateWithDelegatecall(t *testing.T, _targetsBefore, _targetsAfter []string, _removeWasmDBBetween bool, databaseEngine string, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithDatabase(rawdb.DBPebble)
	})
	builder, auth, cleanup := setupProgramTest(t, true, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	storage := deployWasm(t, ctx, auth, l2client, rustFile("storage"))
	multicall := deployWasm(t, ctx, auth, l2client, rustFile("multicall"))

	zero := common.Hash{}
	val := common.HexToHash("0x121233445566")

	data := argsForMulticall(vm.DELEGATECALL, storage, big.NewInt(0), argsForStorageWrite(zero, val))
	storeTx := l2info.PrepareTxTo("Owner", &multicall, l2info.TransferGas, nil, data)

	data = argsForMulticall(vm.DELEGATECALL, storage, big.NewInt(0), argsForStorageRead(zero))
	loadTx := l2info.PrepareTxTo("Owner", &multicall, l2info.TransferGas, nil, data)

	testWasmRecreate(t, builder, localTargetOnly, allWasmTargets, 2, true, storeTx, loadTx, val[:], databaseEngine)
}

// createMapFromDb is used in verifying if wasm store rebuilding works
func createMapFromDb(db ethdb.KeyValueStore) (map[string][]byte, error) {
	iter := db.NewIterator(nil, nil)
	defer iter.Release()

	dataMap := make(map[string][]byte)

	for iter.Next() {
		key := iter.Key()
		value := iter.Value()

		dataMap[string(key)] = value
	}

	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("iterator error: %w", err)
	}

	return dataMap, nil
}

func TestWasmStoreRebuilding(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testWasmStoreRebuilding(t, recorderOpt)
	})
}

func testWasmStoreRebuilding(t *testing.T, builderOpts ...func(*NodeBuilder)) {
	databaseEngine := rawdb.DBLeveldb
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithExtraArchs(allWasmTargets)
		b.WithDatabase(databaseEngine)
	})
	builder, auth, cleanup := setupProgramTest(t, true, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	storage := deployWasm(t, ctx, auth, l2client, rustFile("storage"))

	zero := common.Hash{}
	val := common.HexToHash("0x121233445566")

	// do an onchain call - store value
	storeTx := l2info.PrepareTxTo("Owner", &storage, l2info.TransferGas, nil, argsForStorageWrite(zero, val))
	Require(t, l2client.SendTransaction(ctx, storeTx))
	_, err := EnsureTxSucceeded(ctx, l2client, storeTx)
	Require(t, err)

	testDir := t.TempDir()
	nodeBStack := testhelpers.CreateStackConfigForTest(testDir)
	nodeBStack.DBEngine = databaseEngine
	nodeB, cleanupB := builder.Build2ndNode(t, &SecondNodeParams{stackConfig: nodeBStack})

	_, err = EnsureTxSucceeded(ctx, nodeB.Client, storeTx)
	Require(t, err)

	// make sure reading 2nd value succeeds from 2nd node
	loadTx := l2info.PrepareTxTo("Owner", &storage, l2info.TransferGas, nil, argsForStorageRead(zero))
	result, err := arbutil.SendTxAsCall(ctx, nodeB.Client, loadTx, l2info.GetAddress("Owner"), nil, true)
	Require(t, err)
	if common.BytesToHash(result) != val {
		Fatal(t, "got wrong value")
	}

	wasmDB := nodeB.ExecNode.Backend.ArbInterface().BlockChain().WasmStore()

	storeMap, err := createMapFromDb(wasmDB)
	Require(t, err)

	checkWasmStoreContent(t, wasmDB, builder.execConfig.StylusTarget.WasmTargets(), 1)
	// close nodeB
	cleanupB()

	// delete wasm dir of nodeB
	wasmPath := filepath.Join(testDir, nodeBStack.Name, "wasm")
	dirContents, err := os.ReadDir(wasmPath)
	Require(t, err)
	if len(dirContents) == 0 {
		Fatal(t, "not contents found before delete")
	}
	os.RemoveAll(wasmPath)

	// recreate nodeB - using same source dir (wasm deleted)
	nodeB, cleanupB = builder.Build2ndNode(t, &SecondNodeParams{stackConfig: nodeBStack})
	bc := nodeB.ExecNode.Backend.ArbInterface().BlockChain()

	wasmDBAfterDelete := nodeB.ExecNode.Backend.ArbInterface().BlockChain().WasmStore()
	storeMapAfterDelete, err := createMapFromDb(wasmDBAfterDelete)
	Require(t, err)
	if len(storeMapAfterDelete) != 0 {
		Fatal(t, "non-empty wasm store after it was previously deleted")
	}

	// Start rebuilding and wait for it to finish
	log.Info("starting rebuilding of wasm store")
	execConfig := builder.execConfig
	Require(t, gethexec.RebuildWasmStore(ctx, wasmDBAfterDelete, nodeB.ExecNode.ExecutionDB, execConfig.RPC.MaxRecreateStateDepth, &execConfig.StylusTarget, bc, common.Hash{}, bc.CurrentBlock().Hash()))

	wasmDBAfterRebuild := nodeB.ExecNode.Backend.ArbInterface().BlockChain().WasmStore()

	// Before comparing, check if rebuilding was set to done and then delete the keys that are used to track rebuilding status
	status, err := gethexec.ReadFromKeyValueStore[common.Hash](wasmDBAfterRebuild, gethexec.RebuildingPositionKey)
	Require(t, err)
	if status != gethexec.RebuildingDone {
		Fatal(t, "rebuilding was not set to done after successful completion")
	}
	Require(t, wasmDBAfterRebuild.Delete(gethexec.RebuildingPositionKey))
	Require(t, wasmDBAfterRebuild.Delete(gethexec.RebuildingStartBlockHashKey))

	rebuiltStoreMap, err := createMapFromDb(wasmDBAfterRebuild)
	Require(t, err)

	// Check if rebuilding worked
	if len(storeMap) != len(rebuiltStoreMap) {
		Fatal(t, "size mismatch while rebuilding wasm store:", "want", len(storeMap), "got", len(rebuiltStoreMap))
	}
	for key, value1 := range storeMap {
		value2, exists := rebuiltStoreMap[key]
		if !exists {
			Fatal(t, "rebuilt wasm store doesn't have key from original")
		}
		if !bytes.Equal(value1, value2) {
			Fatal(t, "rebuilt wasm store has incorrect value from original")
		}
	}

	checkWasmStoreContent(t, wasmDBAfterRebuild, builder.execConfig.StylusTarget.WasmTargets(), 1)
	cleanupB()
}

func readModuleHashes(t *testing.T, wasmDB ethdb.KeyValueStore) []common.Hash {
	modulesSet := make(map[common.Hash]struct{})
	asmPrefix := []byte{0x00, 'w'}
	it := wasmDB.NewIterator(asmPrefix, nil)
	defer it.Release()
	for it.Next() {
		key := it.Key()
		if len(key) != rawdb.WasmKeyLen {
			t.Fatalf("unexpected activated module key length, len: %d, key: %v", len(key), key)
		}
		moduleHash := key[rawdb.WasmPrefixLen:]
		if len(moduleHash) != common.HashLength {
			t.Fatalf("Invalid moduleHash length in key: %v, moduleHash: %v", key, moduleHash)
		}
		modulesSet[common.BytesToHash(moduleHash)] = struct{}{}
	}
	modules := make([]common.Hash, 0, len(modulesSet))
	for module := range modulesSet {
		modules = append(modules, module)
	}
	return modules
}

func checkWasmStoreContent(t *testing.T, wasmDB ethdb.KeyValueStore, expectedTargets []rawdb.WasmTarget, numModules int) {
	t.Helper()
	modules := readModuleHashes(t, wasmDB)
	if len(modules) != numModules {
		t.Fatalf("Unexpected number of module hashes found in wasm store, want: %d, have: %d", numModules, len(modules))
	}
	readAsm := func(module common.Hash, target string) []byte {
		wasmTarget := rawdb.WasmTarget(target)
		if !rawdb.IsSupportedWasmTarget(wasmTarget) {
			t.Fatalf("internal test error - unsupported target passed to checkWasmStoreContent: %v", target)
		}
		return func() []byte {
			t.Helper()
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("Failed to read activated asm for target: %v, module: %v", target, module)
				}
			}()
			val, err := rawdb.ReadActivatedAsm(wasmDB, wasmTarget, module)
			if err != nil {
				t.Fatalf("read activated asm failed: %v", err)
			}
			return val
		}()
	}
	for _, module := range modules {
		for _, target := range allWasmTargets {
			var expected bool
			for _, expectedTarget := range expectedTargets {
				if rawdb.WasmTarget(target) == expectedTarget {
					expected = true
					break
				}
			}
			asm := readAsm(module, target)
			if expected && len(asm) == 0 {
				t.Fatalf("Missing asm for target: %v, module: %v", target, module)
			}
			if !expected && len(asm) > 0 {
				t.Fatalf("Found asm for target: %v, module: %v, expected targets: %v", target, module, expectedTargets)
			}
		}
	}
}

func deployWasmAndGetEntrySizeEstimateBytes(
	t *testing.T,
	builder *NodeBuilder,
	auth bind.TransactOpts,
	wasmName string,
) (common.Address, uint64) {
	ctx := builder.ctx
	l2client := builder.L2.Client

	wasm, _ := readWasmFile(t, rustFile(wasmName))
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
	Require(t, err, ", wasmName:", wasmName)

	programAddress := deployContract(t, ctx, auth, l2client, wasm)
	tx, err := arbWasm.ActivateProgram(&auth, programAddress)
	Require(t, err, ", wasmName:", wasmName)
	receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
	Require(t, err, ", wasmName:", wasmName)

	if len(receipt.Logs) != 1 {
		Fatal(t, "expected 1 log while activating, got ", len(receipt.Logs), ", wasmName:", wasmName)
	}
	log, err := arbWasm.ParseProgramActivated(*receipt.Logs[0])
	Require(t, err, ", wasmName:", wasmName)

	statedb, err := builder.L2.ExecNode.Backend.ArbInterface().BlockChain().State()
	Require(t, err, ", wasmName:", wasmName)

	module := statedb.ActivatedAsm(rawdb.LocalTarget(), log.ModuleHash)
	if len(module) == 0 {
		Fatal(t, "missing asm for local target, wasmName:", wasmName)
	}

	entrySizeEstimateBytes := programs.GetEntrySizeEstimateBytes(module, log.Version, true)
	// just a sanity check
	if entrySizeEstimateBytes == 0 {
		Fatal(t, "entrySizeEstimateBytes is 0, wasmName:", wasmName)
	}
	return programAddress, entrySizeEstimateBytes
}

func TestWasmLruCache(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testWasmLruCache(t, recorderOpt)
	})
}

func testWasmLruCache(t *testing.T, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		// TestWasmLruCache shouldn't be run in parallel as it targets global Wasm LRU Cache,
		// programs.ClearWasmLruCache is called in the test.
		b.DontParalellise()
	})
	builder, auth, cleanup := setupProgramTest(t, true, builderOpts...)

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

	auth.GasLimit = 32000000
	auth.Value = oneEth

	fallibleProgramAddress, fallibleEntrySize := deployWasmAndGetEntrySizeEstimateBytes(t, builder, auth, "fallible")
	keccakProgramAddress, keccakEntrySize := deployWasmAndGetEntrySizeEstimateBytes(t, builder, auth, "keccak")
	mathProgramAddress, mathEntrySize := deployWasmAndGetEntrySizeEstimateBytes(t, builder, auth, "math")
	t.Log(
		"entrySizeEstimateBytes, ",
		"fallible:", fallibleEntrySize,
		"keccak:", keccakEntrySize,
		"math:", mathEntrySize,
	)
	if fallibleEntrySize == keccakEntrySize || fallibleEntrySize == mathEntrySize || keccakEntrySize == mathEntrySize {
		Fatal(t, "at least two programs have the same entry size")
	}

	programs.ClearWasmLruCache()
	checkLruCacheMetrics(t, programs.WasmLruCacheMetrics{
		Count:     0,
		SizeBytes: 0,
	})

	programs.SetWasmLruCacheCapacity(fallibleEntrySize - 1)
	// fallible wasm program will not be cached since its size is greater than lru cache capacity
	tx := l2info.PrepareTxTo("Owner", &fallibleProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLruCacheMetrics(t, programs.WasmLruCacheMetrics{
		Count:     0,
		SizeBytes: 0,
	})

	programs.SetWasmLruCacheCapacity(
		fallibleEntrySize + keccakEntrySize + mathEntrySize - 1,
	)
	// fallible wasm program will be cached
	tx = l2info.PrepareTxTo("Owner", &fallibleProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLruCacheMetrics(t, programs.WasmLruCacheMetrics{
		Count:     1,
		SizeBytes: fallibleEntrySize,
	})

	// keccak wasm program will be cached
	tx = l2info.PrepareTxTo("Owner", &keccakProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLruCacheMetrics(t, programs.WasmLruCacheMetrics{
		Count:     2,
		SizeBytes: fallibleEntrySize + keccakEntrySize,
	})

	// math wasm program will be cached, but fallible will be evicted since (fallible + keccak + math) > lruCacheCapacity
	tx = l2info.PrepareTxTo("Owner", &mathProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLruCacheMetrics(t, programs.WasmLruCacheMetrics{
		Count:     2,
		SizeBytes: keccakEntrySize + mathEntrySize,
	})
}

func checkLongTermCacheMetrics(t *testing.T, expected programs.WasmLongTermCacheMetrics) {
	t.Helper()
	longTermMetrics := programs.GetWasmCacheMetrics().LongTerm
	if longTermMetrics.Count != expected.Count {
		t.Fatalf("longTermMetrics.Count, expected: %v, actual: %v", expected.Count, longTermMetrics.Count)
	}
	if longTermMetrics.SizeBytes != expected.SizeBytes {
		t.Fatalf("longTermMetrics.SizeBytes, expected: %v, actual: %v", expected.SizeBytes, longTermMetrics.SizeBytes)
	}
}

func checkLruCacheMetrics(t *testing.T, expected programs.WasmLruCacheMetrics) {
	t.Helper()
	lruMetrics := programs.GetWasmCacheMetrics().Lru
	if lruMetrics.Count != expected.Count {
		t.Fatalf("lruMetrics.Count, expected: %v, actual: %v", expected.Count, lruMetrics.Count)
	}
	if lruMetrics.SizeBytes != expected.SizeBytes {
		t.Fatalf("lruMetrics.SizeBytes, expected: %v, actual: %v", expected.SizeBytes, lruMetrics.SizeBytes)
	}
}

func TestWasmLongTermCache(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testWasmLongTermCache(t, recorderOpt)
	})
}

func testWasmLongTermCache(t *testing.T, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		// TestWasmLongTermCache shouldn't be run in parallel as it targets global Wasm Long Term Cache,
		// programs.ClearWasmLongTermCache is called in the test.
		b.DontParalellise()
	})
	builder, ownerAuth, cleanup := setupProgramTest(t, true, builderOpts...)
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

	arbWasmCache, err := precompilesgen.NewArbWasmCache(types.ArbWasmCacheAddress, builder.L2.Client)
	Require(t, err)
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	Require(t, err)
	ensure(arbOwner.SetInkPrice(&ownerAuth, 10_000))

	ownerAuth.GasLimit = 32000000
	ownerAuth.Value = oneEth

	fallibleProgramAddress, fallibleEntrySize := deployWasmAndGetEntrySizeEstimateBytes(t, builder, ownerAuth, "fallible")
	keccakProgramAddress, keccakEntrySize := deployWasmAndGetEntrySizeEstimateBytes(t, builder, ownerAuth, "keccak")
	mathProgramAddress, mathEntrySize := deployWasmAndGetEntrySizeEstimateBytes(t, builder, ownerAuth, "math")
	t.Log(
		"entrySizeEstimateBytes, ",
		"fallible:", fallibleEntrySize,
		"keccak:", keccakEntrySize,
		"math:", mathEntrySize,
	)
	if fallibleEntrySize == keccakEntrySize || fallibleEntrySize == mathEntrySize || keccakEntrySize == mathEntrySize {
		Fatal(t, "at least two programs have the same entry size")
	}

	ownerAuth.Value = common.Big0

	programs.ClearWasmLongTermCache()
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     0,
		SizeBytes: 0,
	})

	// fallible wasm program will not be cached since caching is not set for this program
	tx := l2info.PrepareTxTo("Owner", &fallibleProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     0,
		SizeBytes: 0,
	})

	ensure(arbWasmCache.CacheProgram(&ownerAuth, fallibleProgramAddress))
	// fallible wasm program will be cached
	tx = l2info.PrepareTxTo("Owner", &fallibleProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     1,
		SizeBytes: fallibleEntrySize,
	})

	// keccak wasm program will be cached
	ensure(arbWasmCache.CacheProgram(&ownerAuth, keccakProgramAddress))
	tx = l2info.PrepareTxTo("Owner", &keccakProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     2,
		SizeBytes: fallibleEntrySize + keccakEntrySize,
	})

	// math wasm program will not be cached
	tx = l2info.PrepareTxTo("Owner", &mathProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     2,
		SizeBytes: fallibleEntrySize + keccakEntrySize,
	})

	// math wasm program will be cached
	ensure(arbWasmCache.CacheProgram(&ownerAuth, mathProgramAddress))
	tx = l2info.PrepareTxTo("Owner", &mathProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     3,
		SizeBytes: fallibleEntrySize + keccakEntrySize + mathEntrySize,
	})

	statedb, err := builder.L2.ExecNode.Backend.ArbInterface().BlockChain().State()
	Require(t, err)
	fallibleProgramHash := statedb.GetCodeHash(fallibleProgramAddress)
	keccakProgramHash := statedb.GetCodeHash(keccakProgramAddress)
	mathProgramHash := statedb.GetCodeHash(mathProgramAddress)

	ensure(arbWasmCache.EvictCodehash(&ownerAuth, keccakProgramHash))
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     2,
		SizeBytes: fallibleEntrySize + mathEntrySize,
	})

	// keccak wasm program will not be cached
	tx = l2info.PrepareTxTo("Owner", &keccakProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     2,
		SizeBytes: fallibleEntrySize + mathEntrySize,
	})

	// keccak wasm program will be cached
	ensure(arbWasmCache.CacheProgram(&ownerAuth, keccakProgramAddress))
	tx = l2info.PrepareTxTo("Owner", &mathProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     3,
		SizeBytes: fallibleEntrySize + keccakEntrySize + mathEntrySize,
	})

	ensure(arbWasmCache.EvictCodehash(&ownerAuth, fallibleProgramHash))
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     2,
		SizeBytes: keccakEntrySize + mathEntrySize,
	})

	ensure(arbWasmCache.EvictCodehash(&ownerAuth, mathProgramHash))
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     1,
		SizeBytes: keccakEntrySize,
	})

	ensure(arbWasmCache.EvictCodehash(&ownerAuth, keccakProgramHash))
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     0,
		SizeBytes: 0,
	})
}

func TestRepopulateWasmLongTermCacheFromLru(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testRepopulateWasmLongTermCacheFromLru(t, recorderOpt)
	})
}

func testRepopulateWasmLongTermCacheFromLru(t *testing.T, builderOpts ...func(*NodeBuilder)) {
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		// TestRepopulateWasmLongTermCacheFromLru shouldn't be run in parallel as it targets global Wasm Long Term Cache and Wasm LRU Cache,
		// programs.ClearWasmLongTermCache and programs.ClearWasmLruCache are called in the test.o
		b.DontParalellise()
	})
	builder, ownerAuth, cleanup := setupProgramTest(t, true, builderOpts...)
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

	arbWasmCache, err := precompilesgen.NewArbWasmCache(types.ArbWasmCacheAddress, builder.L2.Client)
	Require(t, err)
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	Require(t, err)
	ensure(arbOwner.SetInkPrice(&ownerAuth, 10_000))

	ownerAuth.GasLimit = 32000000
	ownerAuth.Value = oneEth

	fallibleProgramAddress, fallibleEntrySize := deployWasmAndGetEntrySizeEstimateBytes(t, builder, ownerAuth, "fallible")
	keccakProgramAddress, keccakEntrySize := deployWasmAndGetEntrySizeEstimateBytes(t, builder, ownerAuth, "keccak")
	mathProgramAddress, mathEntrySize := deployWasmAndGetEntrySizeEstimateBytes(t, builder, ownerAuth, "math")
	if fallibleEntrySize == keccakEntrySize || fallibleEntrySize == mathEntrySize || keccakEntrySize == mathEntrySize {
		Fatal(t, "at least two programs have the same entry size")
	}

	ownerAuth.Value = common.Big0

	programs.ClearWasmLongTermCache()
	programs.ClearWasmLruCache()
	// only 2 out of 3 programs should fit lru
	programs.SetWasmLruCacheCapacity(
		fallibleEntrySize + keccakEntrySize + mathEntrySize - 1,
	)

	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     0,
		SizeBytes: 0,
	})
	checkLruCacheMetrics(t, programs.WasmLruCacheMetrics{
		Count:     0,
		SizeBytes: 0,
	})

	ensure(arbWasmCache.CacheProgram(&ownerAuth, fallibleProgramAddress))
	checkLruCacheMetrics(t, programs.WasmLruCacheMetrics{
		Count:     0,
		SizeBytes: 0,
	})
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     1,
		SizeBytes: fallibleEntrySize,
	})

	// clear long term cache to emulate restart
	programs.ClearWasmLongTermCache()
	programs.ClearWasmLruCache()

	checkLruCacheMetrics(t, programs.WasmLruCacheMetrics{
		Count:     0,
		SizeBytes: 0,
	})
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     0,
		SizeBytes: 0,
	})

	nonce := builder.L2Info.GetInfoWithPrivKey("Owner").Nonce.Load()
	tx := l2info.PrepareTxTo("Owner", &fallibleProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	_, err = arbutil.SendTxAsCall(ctx, l2client, tx, l2info.GetAddress("Owner"), nil, true)
	Require(t, err)
	// restore nonce in L2Info
	builder.L2Info.GetInfoWithPrivKey("Owner").Nonce.Store(nonce)
	// fallibleProgram should be added only to lru cache as the api call should be processed with wasm cache tag = 0
	checkLruCacheMetrics(t, programs.WasmLruCacheMetrics{
		Count:     1,
		SizeBytes: fallibleEntrySize,
	})
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     0,
		SizeBytes: 0,
	})

	tx = l2info.PrepareTxTo("Owner", &keccakProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLruCacheMetrics(t, programs.WasmLruCacheMetrics{
		Count:     2,
		SizeBytes: fallibleEntrySize + keccakEntrySize,
	})
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     0,
		SizeBytes: 0,
	})

	tx = l2info.PrepareTxTo("Owner", &fallibleProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLruCacheMetrics(t, programs.WasmLruCacheMetrics{
		Count:     2,
		SizeBytes: fallibleEntrySize + keccakEntrySize,
	})
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     1,
		SizeBytes: fallibleEntrySize,
	})

	// mathProgram should end up in lru cache and
	// as result fallibleProgram should be evicted as least recently used item (tx that restores the program back to long term cache shouldn't promote the lru item);
	// fallibleProgram should remain in long term cache
	tx = l2info.PrepareTxTo("Owner", &mathProgramAddress, l2info.TransferGas, nil, []byte{0x01})
	ensure(tx, l2client.SendTransaction(ctx, tx))
	checkLruCacheMetrics(t, programs.WasmLruCacheMetrics{
		Count:     2,
		SizeBytes: keccakEntrySize + mathEntrySize,
	})
	checkLongTermCacheMetrics(t, programs.WasmLongTermCacheMetrics{
		Count:     1,
		SizeBytes: fallibleEntrySize,
	})
}

func TestOutOfGasInStorageCacheFlush(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testOutOfGasInStorageCacheFlush(t, recorderOpt)
	})
}

func testOutOfGasInStorageCacheFlush(t *testing.T, builderOpts ...func(*NodeBuilder)) {
	jit := false
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithDatabase(rawdb.DBPebble)
	})
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	ctx := builder.ctx
	defer cleanup()

	testClient2ndNode, cleanup2ndNode := builder.Build2ndNode(t, &SecondNodeParams{nodeConfig: arbnode.ConfigDefaultL1NonSequencerTest()})
	defer cleanup2ndNode()

	// Sets l1 data gas to zero
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	Require(t, err)
	tx, err := arbOwner.SetL1BaseFeeEstimateInertia(&auth, 0)
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
	tx, err = arbOwner.SetL1PricingEquilibrationUnits(&auth, big.NewInt(0))
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
	tx, err = arbOwner.SetL1PricingInertia(&auth, 0)
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
	tx, err = arbOwner.SetL1PricingRewardRate(&auth, 0)
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
	tx, err = arbOwner.SetL1PricePerUnit(&auth, big.NewInt(0))
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
	tx, err = arbOwner.SetPerBatchGasCharge(&auth, 0)
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
	tx, err = arbOwner.SetAmortizedCostCapBips(&auth, 0)
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)

	multiAddr := deployWasm(t, ctx, auth, builder.L2.Client, rustFile("multicall"))

	argsMulticall := func(numberOfStores int) []byte {
		args := multicallEmptyArgs()
		for i := 0; i < numberOfStores; i++ {
			key := testhelpers.RandomHash()
			val := testhelpers.RandomHash()
			args = multicallAppendStore(args, key, val, false, true)
		}
		return args
	}

	// Successful transaction to multicall
	args := argsMulticall(50)
	tx = builder.L2Info.PrepareTxTo("Owner", &multiAddr, uint64(2210000), nil, args)
	err = builder.L2.Client.SendTransaction(ctx, tx)
	Require(t, err)
	receipt, err := builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
	if receipt.GasUsedForL1 != 0 {
		t.Fatalf("expected 0 gas used, got %d", receipt.GasUsedForL1)
	}
	receipt, err = WaitForTx(ctx, testClient2ndNode.Client, tx.Hash(), time.Second*15)
	Require(t, err)
	if receipt.GasUsedForL1 != 0 {
		t.Fatalf("expected 0 gas used, got %d", receipt.GasUsedForL1)
	}

	// Failed transaction to multicall.
	// The transaction will fail during storage flush.
	args = argsMulticall(200)
	tx = builder.L2Info.PrepareTxTo("Owner", &multiAddr, uint64(2210000), nil, args)
	err = builder.L2.Client.SendTransaction(ctx, tx)
	Require(t, err)
	receipt, err = builder.L2.EnsureTxSucceeded(tx)
	if err == nil || err.Error() != fmt.Sprintf("out of gas for tx hash %v", tx.Hash().String()) {
		t.Fatalf("expected out of gas error, got %v", err)
	}
	if receipt.GasUsedForL1 != 0 {
		t.Fatalf("expected 0 gas used, got %d", receipt.GasUsedForL1)
	}
	receipt, err = WaitForTx(ctx, testClient2ndNode.Client, tx.Hash(), time.Second*15)
	Require(t, err)
	if receipt.GasUsedForL1 != 0 {
		t.Fatalf("expected 0 gas used, got %d", receipt.GasUsedForL1)
	}
	blockNumberFailedTx := receipt.BlockNumber

	validateResultAt(t, ctx, builder, arbutil.MessageIndex(blockNumberFailedTx.Uint64()))
}

func TestProgramMemoryFillOverflow(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testProgramMemoryFillOverflow(t, recorderOpt)
	})
}

func testProgramMemoryFillOverflow(t *testing.T, builderOpts ...func(*NodeBuilder)) {
	// Pre-Stylus-v3 (ArbOS < 59) emits the buggy memory.fill that traps on
	// values exceeding 8 bits; that trap is what invokes FilterTx. Stylus v3+
	// masks the value and never traps, so this test must run at ArbOS 51.
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithArbOSVersion(params.ArbosVersion_51)
	})
	builder, auth, cleanup := setupProgramTest(t, true, builderOpts...)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	overflowAddr := deployWasm(t, ctx, auth, l2client, watFile("memory-fill-overflow"))

	tx := l2info.PrepareTxTo("Owner", &overflowAddr, 1e9, nil, nil)
	err := l2client.SendTransaction(ctx, tx)
	if err == nil || !strings.Contains(err.Error(), state.ErrSeqFilter.Error()) {
		t.Fatal("should get filtered, got: ", err)
	}
}

func TestProgramSinglepassOutputSizeLimit(t *testing.T) {
	const maxOutputSize = 64 * 1024

	savedFallback := programs.GetAllowFallback()
	t.Cleanup(func() { programs.SetAllowFallback(savedFallback) })

	builder, auth, cleanup := setupProgramTest(t, true, func(b *NodeBuilder) {
		b.DontParalellise()
		b.execConfig.StylusTarget.AllowFallback = true
		b.execConfig.StylusTarget.MaxSinglepassOutputSize = maxOutputSize
	})
	defer cleanup()

	statedb, err := builder.L2.ExecNode.Backend.ArbInterface().BlockChain().State()
	Require(t, err)
	nodeConfig := programs.GetStylusConfig(statedb)
	if nodeConfig.MaxSinglepassOutputSize != maxOutputSize {
		t.Fatalf("expected Singlepass output limit %d, got: %+v", maxOutputSize, nodeConfig)
	}

	ctx := builder.ctx
	l2client := builder.L2.Client

	wasm, _ := readWasmFile(t, rustFile("multicall"))
	program := deployContract(t, ctx, auth, l2client, wasm)
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
	Require(t, err)

	auth.Value = oneEth
	auth.GasLimit = 32_000_000
	tx, err := arbWasm.ActivateProgram(&auth, program)
	Require(t, err)
	receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
	Require(t, err)
	if len(receipt.Logs) != 1 {
		t.Fatalf("expected one activation log, got %d", len(receipt.Logs))
	}
	activationLog, err := arbWasm.ParseProgramActivated(*receipt.Logs[0])
	Require(t, err)
	craneliftTarget, err := rawdb.CraneliftTarget(rawdb.LocalTarget())
	Require(t, err)
	statedb, err = builder.L2.ExecNode.Backend.ArbInterface().BlockChain().State()
	Require(t, err)
	if asm := statedb.ActivatedAsm(craneliftTarget, activationLog.ModuleHash); len(asm) == 0 {
		t.Fatalf("expected activation to store Cranelift output for target %s", craneliftTarget)
	}
}
