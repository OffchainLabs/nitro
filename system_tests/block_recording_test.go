// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//go:build block_recording

package arbtest

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
)

// fixedRecordGasLimit is used instead of eth_estimateGas for txs that are
// batched or depend on prior unmined txs and therefore cannot be estimated
// independently.
const fixedRecordGasLimit = 32_000_000

// ---------------------------------------------------------------------------
// Pure ETH transfer — no contract interactions
// ---------------------------------------------------------------------------

func TestRecordBlockTransfer(t *testing.T) {
	builder, _, cleanup := setupRecordingTest(t)
	l2info := builder.L2Info
	defer cleanup()

	l2info.GenerateAccount("Receiver")
	tx := l2info.PrepareTx("Owner", "Receiver", l2info.TransferGas, big.NewInt(1e16), nil)
	Require(t, builder.L2.Client.SendTransaction(builder.ctx, tx))
	receipt := requireTxSucceeded(t, builder, tx)

	recordBlockInputs(t, receipt.BlockNumber.Uint64(), builder)
}

// ---------------------------------------------------------------------------
// EVM contract calls — 20 Solidity SSTORE operations, no Stylus
// ---------------------------------------------------------------------------

func TestRecordBlockSolidity(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	l2client := builder.L2.Client
	defer cleanup()

	_, tx, simple, err := localgen.DeploySimple(&auth, l2client)
	Require(t, err)
	requireTxSucceeded(t, builder, tx)

	nonce, err := l2client.PendingNonceAt(builder.ctx, auth.From)
	Require(t, err)
	const numIncrements = 20
	txs := make(types.Transactions, numIncrements)
	for i := 0; i < numIncrements; i++ {
		txs[i], err = simple.Increment(noSendOpts(&auth, nonce+uint64(i)))
		Require(t, err)
	}

	blockNum := sequenceInBlock(t, builder, txs)
	recordBlockInputs(t, blockNum, builder)
}

// ---------------------------------------------------------------------------
// Single Stylus call — one WASM storage write
// ---------------------------------------------------------------------------

func TestRecordBlockStylus(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	programAddress := deployWasm(t, ctx, auth, l2client, rustFile("storage"))

	key, value := recordingKV(0)
	tx := l2info.PrepareTxTo("Owner", &programAddress, l2info.TransferGas, nil, argsForStorageWrite(key, value))
	Require(t, l2client.SendTransaction(ctx, tx))
	receipt := requireTxSucceeded(t, builder, tx)

	recordBlockInputs(t, receipt.BlockNumber.Uint64(), builder)
}

// ---------------------------------------------------------------------------
// Heavy Stylus — 32 cross-contract read/write pairs via multicall
// ---------------------------------------------------------------------------

func TestRecordBlockStylusHeavy(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	storageAddr := deployWasm(t, ctx, auth, l2client, rustFile("storage"))
	multicallAddr := deployWasm(t, ctx, auth, l2client, rustFile("multicall"))

	args := multicallEmptyArgs()
	for i := 0; i < 32; i++ {
		key, value := recordingKV(i)
		args = multicallAppend(args, vm.CALL, storageAddr, argsForStorageWrite(key, value))
		args = multicallAppend(args, vm.CALL, storageAddr, argsForStorageRead(key))
	}

	tx := l2info.PrepareTxTo("Owner", &multicallAddr, 1e9, nil, args)
	Require(t, l2client.SendTransaction(ctx, tx))
	receipt := requireTxSucceeded(t, builder, tx)

	recordBlockInputs(t, receipt.BlockNumber.Uint64(), builder)
}

// ---------------------------------------------------------------------------
// Mixed heavy block — ETH transfers + EVM call + multiple Stylus programs
// ---------------------------------------------------------------------------

func TestRecordBlockMixed(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()

	_, tx, simple, err := localgen.DeploySimple(&auth, l2client)
	Require(t, err)
	requireTxSucceeded(t, builder, tx)

	storageAddr := deployWasm(t, ctx, auth, l2client, rustFile("storage"))
	keccakAddr := deployWasm(t, ctx, auth, l2client, rustFile("keccak"))

	syncOwnerNonce(t, builder)
	ownerNonce := l2info.GetInfoWithPrivKey("Owner").Nonce.Load()

	var txs types.Transactions

	// 3 ETH transfers; PrepareTx auto-increments the l2info nonce.
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("AllMixUser%d", i)
		l2info.GenerateAccount(name)
		txs = append(txs, l2info.PrepareTx("Owner", name, l2info.TransferGas, big.NewInt(1e18), nil))
	}

	txIncrementEmit, err := simple.IncrementEmit(noSendOpts(&auth, ownerNonce+uint64(len(txs))))
	Require(t, err)
	txs = append(txs, txIncrementEmit)

	// The NoSend tx's signer already advanced l2info's counter; defensively
	// re-assert the expected value before handing the counter back to
	// PrepareTxTo.
	l2info.GetInfoWithPrivKey("Owner").Nonce.Store(ownerNonce + uint64(len(txs)))
	txStorage := l2info.PrepareTxTo("Owner", &storageAddr, l2info.TransferGas, nil, argsForStorageWrite(recordingKV(0)))
	txs = append(txs, txStorage)

	// Keccak Stylus program takes 0x01 || preimage directly — no wrapper needed.
	txKeccak := l2info.PrepareTxTo("Owner", &keccakAddr, l2info.TransferGas, nil, append([]byte{0x01}, []byte("mixed test benchmark data")...))
	txs = append(txs, txKeccak)

	blockNum := sequenceInBlock(t, builder, txs)
	recordBlockInputs(t, blockNum, builder)
}

// ---------------------------------------------------------------------------
// Stylus activation — the recorded block contains the
//    ArbWasm.activateProgram tx itself, exercising the activate_v2 hostio.
// ---------------------------------------------------------------------------

func TestRecordBlockStylusActivation(t *testing.T) {
	recordStylusActivation(t, rustFile("storage"))
}

// Same as above but activating a larger program; together the two give
// datapoints for how activation cost scales with program size.
func TestRecordBlockStylusActivationMulticall(t *testing.T) {
	recordStylusActivation(t, rustFile("multicall"))
}

// recordStylusActivation deploys the wasm without activating it (unlike
// deployWasm), then records the block containing the activation tx itself.
func recordStylusActivation(t *testing.T, file string) {
	builder, auth, cleanup := setupRecordingTest(t)
	ctx := builder.ctx
	l2client := builder.L2.Client
	defer cleanup()

	wasm, _ := readWasmFile(t, file)
	auth.GasLimit = fixedRecordGasLimit
	program := deployContract(t, ctx, auth, l2client, wasm)

	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
	Require(t, err)
	auth.Value = oneEth
	tx, err := arbWasm.ActivateProgram(&auth, program)
	Require(t, err)
	receipt := requireTxSucceeded(t, builder, tx)

	recordBlockInputs(t, receipt.BlockNumber.Uint64(), builder)
}

// ---------------------------------------------------------------------------
// Signature-heavy block — many ETH transfers in a single block to amplify
//    ECRecover (sender recovery) signal in profile snapshots.
// ---------------------------------------------------------------------------

func TestRecordBlockSignatures(t *testing.T) {
	builder, _, cleanup := setupRecordingTest(t)
	l2info := builder.L2Info
	defer cleanup()

	const numTransfers = 50
	txs := make(types.Transactions, numTransfers)
	for i := 0; i < numTransfers; i++ {
		name := fmt.Sprintf("SigReceiver%d", i)
		l2info.GenerateAccount(name)
		txs[i] = l2info.PrepareTx("Owner", name, l2info.TransferGas, big.NewInt(1e16), nil)
	}

	blockNum := sequenceInBlock(t, builder, txs)
	recordBlockInputs(t, blockNum, builder)
}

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
	// driven with that contract's calldata (see testSdkStorage).
	program := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("sdk-storage"))
	populate := crypto.Keccak256([]byte("populate()"))[:4]
	sendRecord(t, builder, prepareTo(builder, program, 1e9, nil, populate))
}

// A realistic ERC-20 workload.
func TestRecordBlockErc20(t *testing.T) {
	builder, auth, cleanup := setupRecordingTest(t)
	defer cleanup()

	program := deployWasm(t, builder.ctx, auth, builder.L2.Client, rustFile("erc20"))
	mint := crypto.Keccak256([]byte("mint()"))[:4]
	sendRecord(t, builder, prepareTo(builder, program, 1e9, nil, mint))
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

// setupRecordingTest wraps setupProgramTest, pinning the ink price back to
// the chain default: setupProgramTest randomizes it (1..20000), which makes
// Stylus gas costs swing 10,000x between runs — enough to run the heavy
// multicall test out of gas against ArbOS's per-tx gas clamp — and makes
// recordings non-comparable across runs.
func setupRecordingTest(t *testing.T) (*NodeBuilder, bind.TransactOpts, func()) {
	builder, auth, cleanup := setupProgramTest(t, true)
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	Require(t, err)
	tx, err := arbOwner.SetInkPrice(&auth, 10_000)
	Require(t, err)
	requireTxSucceeded(t, builder, tx)
	return builder, auth, cleanup
}

// recordingKV returns deterministic storage key/value pairs so recorded
// blocks don't vary across runs.
func recordingKV(i int) (common.Hash, common.Hash) {
	key := crypto.Keccak256Hash([]byte(fmt.Sprintf("recording-key-%d", i)))
	value := crypto.Keccak256Hash([]byte(fmt.Sprintf("recording-value-%d", i)))
	return key, value
}

// requireTxSucceeded waits for a transaction to be included and asserts success.
func requireTxSucceeded(t *testing.T, builder *NodeBuilder, tx *types.Transaction) *types.Receipt {
	t.Helper()
	receipt, err := EnsureTxSucceeded(builder.ctx, builder.L2.Client, tx)
	Require(t, err)
	return receipt
}

// recordBlockInputs dumps block inputs for the given block number.
func recordBlockInputs(t *testing.T, blockNum uint64, builder *NodeBuilder) {
	t.Helper()
	recordBlock(t, blockNum, builder, rawdb.TargetWavm, rawdb.TargetWasm, rawdb.LocalTarget())
}

// sequenceInBlock bypasses the sequencer's one-tx-per-block loop and forces
// all txs into a single block, asserting each succeeded. Mirrors
// sequenceTransactionsInTheSameBlock (common_test.go), expanded here to pin
// the header timestamp to the parent block's so that recorded blocks don't
// depend on wall-clock time.
func sequenceInBlock(t *testing.T, builder *NodeBuilder, txs types.Transactions) uint64 {
	t.Helper()
	ctx := builder.ctx
	l2client := builder.L2.Client

	sequencer := builder.L2.ExecNode.Sequencer
	sequencer.Pause()
	defer sequencer.Activate()

	header, hooks := sequencer.MakeSameBlockSequencingHooksAndHeaderForTest(t, txs)
	lastBlock, err := l2client.BlockByNumber(ctx, nil)
	Require(t, err)
	header.Timestamp = lastBlock.Time()

	block, _ := sequenceTransactions(t, builder, header, hooks)
	sequencer.DispatchPendingFilteredTxReportsForTest(t)

	for i, tx := range txs {
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		if receipt.BlockNumber.Uint64() != block.NumberU64() {
			t.Fatalf("tx %d in block %d, expected block %d", i, receipt.BlockNumber.Uint64(), block.NumberU64())
		}
	}
	return block.NumberU64()
}

// syncOwnerNonce defensively aligns l2info's internal nonce counter for
// "Owner" with the on-chain pending nonce. Auth-signed txs (DeploySimple,
// deployWasm) do advance the counter via the signer callback, so this is a
// re-assert rather than a correction — kept so the nonce bookkeeping in
// TestRecordBlockMixed doesn't silently depend on that implementation
// detail.
func syncOwnerNonce(t *testing.T, builder *NodeBuilder) {
	t.Helper()
	nonce, err := builder.L2.Client.PendingNonceAt(builder.ctx, builder.L2Info.GetAddress("Owner"))
	Require(t, err)
	builder.L2Info.GetInfoWithPrivKey("Owner").Nonce.Store(nonce)
}

// noSendOpts returns auth with NoSend=true, an explicit nonce, and a fixed
// gas limit (see fixedRecordGasLimit).
func noSendOpts(auth *bind.TransactOpts, nonce uint64) *bind.TransactOpts {
	opts := *auth
	opts.NoSend = true
	opts.Nonce = new(big.Int).SetUint64(nonce)
	opts.GasLimit = fixedRecordGasLimit
	return &opts
}
