// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//go:build block_recording && block_recording_stylus

package arbtest

// The Stylus half of the block-recording corpus: contract-to-contract calls,
// error paths, and the user_host hostio surface. These are the slowest and most
// numerous recordings, so they carry a tag of their own and can be left out.
//
// Both tags are required: the shared helpers these tests call —
// setupRecordingTest, recordBlockInputs, recordingKV — live in
// block_recording_test.go behind `block_recording`, so this file extends that
// build rather than being one of its own.

import (
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
)

// ---------------------------------------------------------------------------
// Contract-to-contract calls
// ---------------------------------------------------------------------------

// Stylus CALLing another Stylus program.
func TestRecordBlockCallStylusToStylus(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	storageAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("storage"))
	multicallAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("multicall"))

	key, value := recordingKV(0)
	args := multicallEmptyArgs()
	args = multicallAppend(args, vm.CALL, storageAddr, argsForStorageWrite(key, value))
	args = multicallAppend(args, vm.CALL, storageAddr, argsForStorageRead(key))

	sendRecord(t, builder, prepareTo(builder, multicallAddr, 1e9, nil, args))
}

// DELEGATECALL — storage writes land in the caller's account.
func TestRecordBlockCallDelegate(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	storageAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("storage"))
	multicallAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("multicall"))

	key, value := recordingKV(1)
	args := multicallEmptyArgs()
	args = multicallAppend(args, vm.DELEGATECALL, storageAddr, argsForStorageWrite(key, value))

	sendRecord(t, builder, prepareTo(builder, multicallAddr, 1e9, nil, args))
}

// STATICCALL — read-only reentry into another program.
func TestRecordBlockCallStatic(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	storageAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("storage"))
	multicallAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("multicall"))

	key, _ := recordingKV(2)
	args := multicallEmptyArgs()
	args = multicallAppend(args, vm.STATICCALL, storageAddr, argsForStorageRead(key))

	sendRecord(t, builder, prepareTo(builder, multicallAddr, 1e9, nil, args))
}

// CALL carrying value, exercising the value-transfer path of call_contract.
func TestRecordBlockCallWithValue(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	storageAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("storage"))
	multicallAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("multicall"))

	key, value := recordingKV(3)
	inner := argsForStorageWrite(key, value)
	args := append([]byte{0x01}, argsForMulticall(vm.CALL, storageAddr, big.NewInt(1e12), inner)[1:]...)

	sendRecord(t, builder, prepareTo(builder, multicallAddr, 1e9, big.NewInt(1e14), args))
}

// 32-deep self-recursive multicall chain that succeeds — the nested-cothread case.
func TestRecordBlockCallNestedDeep(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	multicallAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("multicall"))

	args := multicallEmptyArgs()
	for i := 0; i < 32; i++ {
		args = multicallAppend(multicallEmptyArgs(), vm.CALL, multicallAddr, args)
	}

	sendRecord(t, builder, prepareTo(builder, multicallAddr, 1e9, nil, args))
}

// Stylus calling a Solidity contract.
func TestRecordBlockCallStylusToEvm(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	simpleAddr, tx, _, err := localgen.DeploySimple(&auth, builder.L2.Client)
	Require(t, err)
	requireTxSucceeded(t, builder, tx)
	multicallAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("multicall"))

	increment := crypto.Keccak256([]byte("increment()"))[:4]
	args := multicallEmptyArgs()
	args = multicallAppend(args, vm.CALL, simpleAddr, increment)

	sendRecord(t, builder, prepareTo(builder, multicallAddr, 1e9, nil, args))
}

// Solidity contract calling a Stylus program (ProgramTest.callKeccak).
func TestRecordBlockCallEvmToStylus(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	keccakAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("keccak"))
	_, tx, mock, err := localgen.DeployProgramTest(&auth, builder.L2.Client)
	Require(t, err)
	requireTxSucceeded(t, builder, tx)

	preimage := []byte("recorded evm-to-stylus call")
	tx, err = mock.CallKeccak(&auth, keccakAddr, append([]byte{0x01}, preimage...))
	Require(t, err)
	recordTxBlock(t, builder, tx)
}

// CREATE1 from inside a Stylus program.
func TestRecordBlockCreate1(t *testing.T) {
	recordCreate(t, false)
}

// CREATE2 from inside a Stylus program.
func TestRecordBlockCreate2(t *testing.T) {
	recordCreate(t, true)
}

func recordCreate(t *testing.T, useCreate2 bool) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	createAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("create"))
	storageWasm, _ := readWasmFile(t, rustFile("storage"))
	deployCode := deployContractInitCode(storageWasm, false)
	startValue := big.NewInt(1e12)

	var args []byte
	if useCreate2 {
		salt := crypto.Keccak256Hash([]byte("recording-salt"))
		args = append([]byte{0x02}, common.BigToHash(startValue).Bytes()...)
		args = append(args, salt[:]...)
	} else {
		args = append([]byte{0x01}, common.BigToHash(startValue).Bytes()...)
	}
	args = append(args, deployCode...)

	sendRecord(t, builder, prepareTo(builder, createAddr, 1e9, startValue, args))
}

// ---------------------------------------------------------------------------
// Errors and failure recovery
// ---------------------------------------------------------------------------

// A Stylus program that reverts.
func TestRecordBlockRevert(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	fallibleAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("fallible"))

	tx := prepareTo(builder, fallibleAddr, builder.L2Info.TransferGas, nil, []byte{0x00})
	Require(t, builder.L2.Client.SendTransaction(builder.ctx, tx))
	receipt := EnsureTxFailed(t, builder.ctx, builder.L2.Client, tx)
	recordBlockInputs(t, receipt.BlockNumber.Uint64(), builder)
}

// The same program succeeding, so the pair differs only in outcome.
func TestRecordBlockRevertSuccessTwin(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	fallibleAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("fallible"))
	sendRecord(t, builder, prepareTo(builder, fallibleAddr, builder.L2Info.TransferGas, nil, []byte{0x01}))
}

// Failure at the bottom of a 32-deep call chain — exercises unwinding every
// nested cothread. Mirrors the recovery case in errorTest.
func TestRecordBlockRevertNestedDeep(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	multicallAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("multicall"))

	args := []byte{}
	for i := 0; i < 32; i++ {
		args = argsForMulticall(vm.CALL, multicallAddr, nil, args)
	}

	tx := prepareTo(builder, multicallAddr, 1e9, nil, args)
	Require(t, builder.L2.Client.SendTransaction(builder.ctx, tx))
	receipt := EnsureTxFailed(t, builder.ctx, builder.L2.Client, tx)
	recordBlockInputs(t, receipt.BlockNumber.Uint64(), builder)
}

// Out of gas via an infinite loop — the OutOfInk path.
func TestRecordBlockOutOfGas(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	userWasm := deployWasm(t, builder.ctx, auth, builder.L2.Client, "../crates/prover/test-cases/user.wat")

	// A 4-byte input selects the program's infinite-loop entry point.
	tx := prepareTo(builder, userWasm, 1_000_000, nil, make([]byte, 4))
	Require(t, builder.L2.Client.SendTransaction(builder.ctx, tx))
	receipt := EnsureTxFailed(t, builder.ctx, builder.L2.Client, tx)
	recordBlockInputs(t, receipt.BlockNumber.Uint64(), builder)
}

// exit_early with revert data preserved.
func TestRecordBlockExitEarly(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	earlyAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, "../crates/stylus/tests/exit-early/exit-early.wat")
	_, tx, mock, err := localgen.DeployProgramTest(&auth, builder.L2.Client)
	Require(t, err)
	requireTxSucceeded(t, builder, tx)

	data := append([]byte{0x01}, []byte("recorded early exit payload")...)
	tx, err = mock.CheckRevertData(&auth, earlyAddr, data, data)
	Require(t, err)
	recordTxBlock(t, builder, tx)
}

// A panic after a storage write — state must be rolled back.
func TestRecordBlockPanicAfterWrite(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	panicAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, "../crates/stylus/tests/exit-early/panic-after-write.wat")
	_, tx, mock, err := localgen.DeployProgramTest(&auth, builder.L2.Client)
	Require(t, err)
	requireTxSucceeded(t, builder, tx)

	data := append([]byte{0x01}, []byte("recorded panic payload")...)
	tx, err = mock.CheckRevertData(&auth, panicAddr, data, []byte{})
	Require(t, err)
	recordTxBlock(t, builder, tx)
}

// ---------------------------------------------------------------------------
// user_host hostio coverage, driven through the hostio-test program
// ---------------------------------------------------------------------------

// recordHostioBlock deploys hostio-test and records one block containing a
// single call to the named Solidity-style method.
func recordHostioBlock(t *testing.T, method string, value *big.Int, args ...any) {
	t.Helper()
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	program := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("hostio-test"))
	data := encodeHostioTestCalldata(t, method, args)
	sendRecord(t, builder, prepareTo(builder, program, 1e9, value, data))
}

func TestRecordBlockHostioBlockNumber(t *testing.T) { recordHostioBlock(t, "blockNumber", nil) }
func TestRecordBlockHostioBlockTimestamp(t *testing.T) {
	recordHostioBlock(t, "blockTimestamp", nil)
}
func TestRecordBlockHostioBlockBasefee(t *testing.T)  { recordHostioBlock(t, "blockBasefee", nil) }
func TestRecordBlockHostioBlockCoinbase(t *testing.T) { recordHostioBlock(t, "blockCoinbase", nil) }
func TestRecordBlockHostioBlockGasLimit(t *testing.T) { recordHostioBlock(t, "blockGasLimit", nil) }
func TestRecordBlockHostioChainId(t *testing.T)       { recordHostioBlock(t, "chainid", nil) }
func TestRecordBlockHostioContractAddress(t *testing.T) {
	recordHostioBlock(t, "contractAddress", nil)
}
func TestRecordBlockHostioMsgSender(t *testing.T) { recordHostioBlock(t, "msgSender", nil) }

// hostio-test's msgValue entry point is not payable, so the transaction carries
// no value; the hostio still runs and observes zero.
func TestRecordBlockHostioMsgValue(t *testing.T) { recordHostioBlock(t, "msgValue", nil) }
func TestRecordBlockHostioTxOrigin(t *testing.T) { recordHostioBlock(t, "txOrigin", nil) }
func TestRecordBlockHostioTxGasPrice(t *testing.T) {
	recordHostioBlock(t, "txGasPrice", nil)
}
func TestRecordBlockHostioTxInkPrice(t *testing.T) { recordHostioBlock(t, "txInkPrice", nil) }
func TestRecordBlockHostioEvmGasLeft(t *testing.T) { recordHostioBlock(t, "evmGasLeft", nil) }
func TestRecordBlockHostioEvmInkLeft(t *testing.T) { recordHostioBlock(t, "evmInkLeft", nil) }
func TestRecordBlockHostioReturnDataSize(t *testing.T) {
	recordHostioBlock(t, "returnDataSize", nil)
}

func TestRecordBlockHostioKeccak(t *testing.T) {
	recordHostioBlock(t, "keccak", nil, []byte("recorded keccak preimage"))
}

func TestRecordBlockHostioMath(t *testing.T) {
	// One block per math hostio would be wasteful; mathAddMod alone still
	// exercises the 256-bit path, and the dedicated math program below covers
	// the rest in a single transaction.
	recordHostioBlock(t, "mathAddMod", nil, big.NewInt(7), big.NewInt(11), big.NewInt(13))
}

func TestRecordBlockHostioMathDiv(t *testing.T) {
	recordHostioBlock(t, "mathDiv", nil, big.NewInt(1e18), big.NewInt(7))
}

func TestRecordBlockHostioMathPow(t *testing.T) {
	recordHostioBlock(t, "mathPow", nil, big.NewInt(3), big.NewInt(64))
}

func TestRecordBlockHostioTransientStore(t *testing.T) {
	key, value := recordingKV(10)
	recordHostioBlock(t, "transientStoreBytes32", nil, key, value)
}

func TestRecordBlockHostioTransientLoad(t *testing.T) {
	key, _ := recordingKV(11)
	recordHostioBlock(t, "transientLoadBytes32", nil, key)
}

func TestRecordBlockHostioEmitLog(t *testing.T) {
	t1, t2 := recordingKV(12)
	t3, t4 := recordingKV(13)
	recordHostioBlock(t, "emitLog", nil, []byte("recorded log data"), int8(4), t1, t2, t3, t4)
}

// Account-introspection hostios, pointed at a deployed Stylus program so the
// code/codehash paths return something non-trivial.
func recordHostioAccountBlock(t *testing.T, method string) {
	t.Helper()
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	target := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("storage"))
	program := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("hostio-test"))
	data := encodeHostioTestCalldata(t, method, []any{target})
	sendRecord(t, builder, prepareTo(builder, program, 1e9, nil, data))
}

func TestRecordBlockHostioAccountBalance(t *testing.T) {
	recordHostioAccountBlock(t, "accountBalance")
}
func TestRecordBlockHostioAccountCode(t *testing.T) { recordHostioAccountBlock(t, "accountCode") }
func TestRecordBlockHostioAccountCodeSize(t *testing.T) {
	recordHostioAccountBlock(t, "accountCodeSize")
}
func TestRecordBlockHostioAccountCodehash(t *testing.T) {
	recordHostioAccountBlock(t, "accountCodehash")
}

// ---------------------------------------------------------------------------
// Whole-program workloads
// ---------------------------------------------------------------------------

// Storage cache: interleaved writes, reads and explicit cache clears, which
// drive storage_flush_cache in both its flushing and clearing forms.
func TestRecordBlockStorageCache(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	multicallAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("multicall"))

	args := multicallEmptyArgs()
	for i := 0; i < 4; i++ {
		key, value := recordingKV(20 + i)
		args = multicallAppendStore(args, key, value, false, false)
		args = multicallAppendLoad(args, key, false)
	}
	args = multicallAppendClearCache(args)
	for i := 0; i < 4; i++ {
		key, _ := recordingKV(20 + i)
		args = multicallAppendLoad(args, key, true)
	}

	sendRecord(t, builder, prepareTo(builder, multicallAddr, 1e9, nil, args))
}

// The dedicated math program, driven by the Solidity harness.
func TestRecordBlockMath(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	program := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("math"))
	_, tx, mock, err := localgen.DeployProgramTest(&auth, builder.L2.Client)
	Require(t, err)
	requireTxSucceeded(t, builder, tx)

	tx, err = mock.MathTest(&auth, program)
	Require(t, err)
	recordTxBlock(t, builder, tx)
}

// emit_log with a varying number of topics.
func TestRecordBlockLog(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	logAddr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("log"))

	topics := []common.Hash{}
	for i := 0; i < 3; i++ {
		topic, _ := recordingKV(30 + i)
		topics = append(topics, topic)
	}
	args := []byte{byte(len(topics))}
	for _, topic := range topics {
		args = append(args, topic[:]...)
	}
	args = append(args, []byte("recorded log payload")...)

	sendRecord(t, builder, prepareTo(builder, logAddr, 1e9, nil, args))
}

// read_return_data / return_data_size with partial reads.
func TestRecordBlockReturnData(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	addr := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("read-return-data"))

	// callType, offset, size, expectedSize, count — then the payload to echo.
	params := [20]byte{}
	binary.BigEndian.PutUint32(params[0:4], 1)
	binary.BigEndian.PutUint32(params[4:8], 0)
	binary.BigEndian.PutUint32(params[8:12], 5)
	binary.BigEndian.PutUint32(params[12:16], 4)
	binary.BigEndian.PutUint32(params[16:20], 2)
	callData := append(params[:], []byte{0, 1, 2, 3}...)

	sendRecord(t, builder, prepareTo(builder, addr, 1e9, nil, callData))
}

// The SDK storage program, which exercises a wide spread of storage layouts.
func TestRecordBlockSdkStorage(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	// sdk-storage mirrors the Solidity SdkStorage contract's ABI, so it is
	// driven with that contract's calldata, as system_tests/v2/stylus's ProgramSdkStorage is.
	program := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("sdk-storage"))
	populate := crypto.Keccak256([]byte("populate()"))[:4]
	sendRecord(t, builder, prepareTo(builder, program, 1e9, nil, populate))
}

// A realistic ERC-20 workload.
func TestRecordBlockErc20(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	program := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("erc20"))
	// mint() is payable and mints msg_value, so a valueless call would record
	// a mint of zero: balance 0 to 0, supply 0 to 0, and no workload at all.
	mint := crypto.Keccak256([]byte("mint()"))[:4]
	sendRecord(t, builder, prepareTo(builder, program, 1e9, big.NewInt(1e15), mint))
}

// A large keccak workload — the heaviest pure-compute Stylus block.
func TestRecordBlockKeccakHeavy(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	program := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("keccak-100"))
	preimage := []byte("recorded keccak-100 workload")
	sendRecord(t, builder, prepareTo(builder, program, 1e9, nil, append([]byte{0x01}, preimage...)))
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// prepareTo builds an Owner-signed transaction to the given address.
func prepareTo(builder *NodeBuilder, to common.Address, gas uint64, value *big.Int, data []byte) *types.Transaction {
	return builder.L2Info.PrepareTxTo("Owner", &to, gas, value, data)
}

// sendRecord sends a transaction, requires it to succeed, and records its block.
func sendRecord(t *testing.T, builder *NodeBuilder, tx *types.Transaction) {
	t.Helper()
	Require(t, builder.L2.Client.SendTransaction(builder.ctx, tx))
	receipt := requireTxSucceeded(t, builder, tx)
	recordBlockInputs(t, receipt.BlockNumber.Uint64(), builder)
}

// recordTxBlock records the block of an already-submitted transaction.
func recordTxBlock(t *testing.T, builder *NodeBuilder, tx *types.Transaction) {
	t.Helper()
	receipt := requireTxSucceeded(t, builder, tx)
	recordBlockInputs(t, receipt.BlockNumber.Uint64(), builder)
}

func encodeHostioTestCalldata(t *testing.T, solFunc string, args []any) []byte {
	packer, _ := util.NewCallParser(localgen.HostioTestABI, solFunc)
	data, err := packer(args...)
	Require(t, err)
	return data
}

func multicallAppendClearCache(args []byte) []byte {
	var action byte = 0x20
	args[0] += 1
	args = binary.BigEndian.AppendUint32(args, 1) // length
	args = append(args, action)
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
