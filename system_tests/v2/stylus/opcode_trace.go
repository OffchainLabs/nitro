// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

// opcodeTraceTests assert that the struct logger shows each hostio as its EVM opcode,
// with the stack that opcode would have.
var opcodeTraceTests = []systest.Scenario{
	systest.Test(testRunStylusOpcodeTraceStorage, withStorageMultigasArbOS),
	systest.Test(testRunStylusOpcodeTraceNativeKeccak, withInkArbOS),
	systest.Test(testRunStylusOpcodeTraceMath, withInkArbOS),
	systest.Test(testRunStylusOpcodeTraceExit, withInkArbOS,
		// The sequencer would otherwise refuse the panicking program's cheap revert instead of mining it.
		systest.WithExecConfigOverride(func(c *gethexec.Config) { c.Sequencer.MaxRevertGasReject = 0 }),
	),
	systest.Test(testRunStylusOpcodeTraceEvmData, withInkArbOS),
	systest.Test(testRunStylusOpcodeTraceLog, withInkArbOS),
	systest.Test(testRunStylusOpcodeTraceReturnDataSize, withInkArbOS),
	systest.Test(testRunStylusOpcodeTraceCall, withInkArbOS),
	systest.Test(testRunStylusOpcodeTraceCreate, withInkArbOS),
	systest.Test(testRunStylusOpcodeTraceEquivalence, withInkArbOS),
	systest.Test(testRunStylusHugeWriteResultTrace, withInkArbOS),
}

// skipStack marks a stack value requireOpcode doesn't check.
var skipStack = []byte("skip")

func testRunStylusOpcodeTraceStorage(env *systest.Env) {
	storage := env.L2.DeployWasm("Owner", systest.RustProgram("storage"))
	key, value := testhelpers.RandomHash(), testhelpers.RandomHash()
	// The storage program's transient actions follow its persistent ones by 2.
	transient := func(args []byte) []byte {
		args[0] += 2
		return args
	}

	logs := traceProgramTx(env, storage, nil, argsForStorageWrite(key, value), false)
	requireOpcode(env, logs, 3, vm.SSTORE, key[:], value[:])

	logs = traceProgramTx(env, storage, nil, argsForStorageRead(key), false)
	requireResult(env, logs, 3, vm.SLOAD, value[:], key[:])

	logs = traceProgramTx(env, storage, nil, transient(argsForStorageWrite(key, value)), false)
	requireOpcode(env, logs, 3, vm.TSTORE, key[:], value[:])

	logs = traceProgramTx(env, storage, nil, transient(argsForStorageRead(key)), false)
	requireResult(env, logs, 3, vm.TLOAD, nil, key[:])
}

func testRunStylusOpcodeTraceNativeKeccak(env *systest.Env) {
	keccak := env.L2.DeployWasm("Owner", systest.WatProgram("timings/keccak"))
	rounds := binary.LittleEndian.AppendUint32(nil, 1)
	args := slices.Concat(rounds, testhelpers.RandomSlice(123))
	// The program hashes its whole calldata, rounds included.
	hash := crypto.Keccak256Hash(args)

	logs := traceProgramTx(env, keccak, nil, args, false)
	requireResult(env, logs, 3, vm.KECCAK256, hash[:], nil, uint64Bytes(len(args)))
}

func testRunStylusOpcodeTraceMath(env *systest.Env) {
	mathProgram := env.L2.DeployWasm("Owner", systest.RustProgram("math"))
	logs := traceProgramTx(env, mathProgram, nil, nil, false)

	value := common.Hex2Bytes("eddecf107b5740cef7f5a01e3ea7e287665c4e75a8eb6afae2fda2e3d4367786")
	unknown := common.Hex2Bytes("c6178c2de1078cd36c3bd302cde755340d7f17fcb3fcc0b9c333ba03b217029f")
	ed25519 := common.Hex2Bytes("fffffffffffffffffffffffffffffffffffffffffffffffffffffffefffffc2f")
	results := [][]byte{
		common.Hex2Bytes("b28a98598473836430b84078e55690d279cca19b9922f248c6a6ad6588d12494"),
		common.Hex2Bytes("265b7ffdc26469bd58409a734987e66a5ece71a2312970d5403f395d24a31b85"),
		common.Hex2Bytes("00000000000000002947e87fd2cf7e1eacd01ef1286c0d795168d90db4fc5bb3"),
		common.Hex2Bytes("c4b1cfcc1423392b29d826de0b3779a096d543ad2b71f34aa4596bd97f493fbb"),
		common.Hex2Bytes("00000000000000000000000000000000000000000000000015d41b922f2eafc5"),
	}

	requireResult(env, logs, 3, vm.MULMOD, results[0], value, unknown, ed25519)
	requireResult(env, logs, 5, vm.ADDMOD, results[1], results[0], ed25519, unknown)
	requireResult(env, logs, 7, vm.DIV, results[2], results[1], value[:8])
	requireResult(env, logs, 9, vm.EXP, results[3], results[2], ed25519[24:32])
	requireResult(env, logs, 11, vm.MOD, results[4], results[3], unknown[:8])
}

func testRunStylusOpcodeTraceExit(env *systest.Env) {
	storage := env.L2.DeployWasm("Owner", systest.RustProgram("storage"))
	logs := traceProgramTx(env, storage, nil, argsForStorageRead(testhelpers.RandomHash()), false)
	requireOpcode(env, logs, 5, vm.RETURN, nil, uint64Bytes(32))

	exitEarly := env.L2.DeployWasm("Owner", systest.WatProgram("exit-early/exit-early"))
	logs = traceProgramTx(env, exitEarly, nil, nil, false)
	requireOpcode(env, logs, 3, vm.STOP)

	panicAfterWrite := env.L2.DeployWasm("Owner", systest.WatProgram("exit-early/panic-after-write"))
	logs = traceProgramTx(env, panicAfterWrite, nil, nil, true)
	requireOpcode(env, logs, 3, vm.REVERT, nil, uint64Bytes(len("execution reverted")))
}

func testRunStylusOpcodeTraceEvmData(env *systest.Env) {
	evmData := env.L2.DeployWasm("Owner", systest.RustProgram("evm-data"))
	faucet := env.L2.Info.GetAddress("Faucet")
	ecrecover := common.BigToAddress(big.NewInt(1))
	args := slices.Concat(faucet.Bytes(), ecrecover.Bytes(), types.ArbosTestAddress.Bytes(), evmData.Bytes(), burnArbGasCalldata(env, 1_000_000))
	logs := traceProgramTx(env, evmData, nil, args, false)

	code := env.L2.CodeAt(evmData, nil)
	owner := env.L2.Info.GetAddress("Owner")

	requireOpcode(env, logs, 2, vm.CALLDATACOPY, nil, nil, uint64Bytes(len(args)))
	requireResult(env, logs, 3, vm.BALANCE, env.L2.BalanceAt(faucet).Bytes(), faucet[:])
	requireResult(env, logs, 9, vm.EXTCODEHASH, crypto.Keccak256(code), evmData[:])
	requireResult(env, logs, 11, vm.EXTCODESIZE, uint64Bytes(len(code)), evmData[:])
	requireOpcode(env, logs, 13, vm.EXTCODECOPY, evmData[:], nil, nil, uint64Bytes(len(code)))
	requireResult(env, logs, 26, vm.BASEFEE, skipStack)
	requireResult(env, logs, 28, vm.CHAINID, env.L2.ChainID().Bytes())
	requireResult(env, logs, 30, vm.COINBASE, skipStack)
	requireResult(env, logs, 32, vm.GASLIMIT, skipStack)
	requireResult(env, logs, 34, vm.TIMESTAMP, skipStack)
	requireResult(env, logs, 36, vm.ADDRESS, evmData[:])
	requireResult(env, logs, 38, vm.CALLER, owner[:])
	requireResult(env, logs, 40, vm.CALLVALUE, nil)
	requireResult(env, logs, 42, vm.ORIGIN, owner[:])
	requireResult(env, logs, 44, vm.GASPRICE, skipStack)
	// tx_ink_price shows as a second GASPRICE.
	requireResult(env, logs, 46, vm.GASPRICE, skipStack)
	requireResult(env, logs, 48, vm.NUMBER, skipStack)
	// evm_gas_left and evm_ink_left both show as GAS.
	requireResult(env, logs, 50, vm.GAS, skipStack)
	requireResult(env, logs, 52, vm.GAS, skipStack)
}

func testRunStylusOpcodeTraceLog(env *systest.Env) {
	logger := env.L2.DeployWasm("Owner", systest.RustProgram("log"))
	const topics, dataSize = 4, 123
	stack := [][]byte{nil, uint64Bytes(dataSize)}
	args := []byte{topics}
	for range topics {
		topic := testhelpers.RandomSlice(32)
		stack = append(stack, topic)
		args = append(args, topic...)
	}
	args = append(args, testhelpers.RandomSlice(dataSize)...)

	logs := traceProgramTx(env, logger, nil, args, false)
	requireOpcode(env, logs, 3, vm.LOG4, stack...)
}

func testRunStylusOpcodeTraceReturnDataSize(env *systest.Env) {
	returnDataSize := env.L2.DeployWasm("Owner", systest.WatProgram("timings/return_data_size"))
	rounds := binary.LittleEndian.AppendUint32(nil, 1)
	logs := traceProgramTx(env, returnDataSize, nil, rounds, false)
	requireResult(env, logs, 3, vm.RETURNDATASIZE, nil)
}

func testRunStylusOpcodeTraceCall(env *systest.Env) {
	storage := env.L2.DeployWasm("Owner", systest.RustProgram("storage"))
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	inner := argsForStorageRead(testhelpers.RandomHash())
	innerSize := uint64Bytes(len(inner))

	args := argsForMulticall(vm.CALL, storage, nil, inner)
	args = multicallAppend(args, vm.DELEGATECALL, storage, inner)
	args = multicallAppend(args, vm.STATICCALL, storage, inner)
	logs := traceProgramTx(env, multicall, nil, args, false)

	requireOpcode(env, logs, 3, vm.CALL, skipStack, storage[:], nil, nil, innerSize, nil, nil)
	// The SDK reads the return data size before copying it, which puts RETURNDATASIZE
	// and POP ahead of RETURNDATACOPY.
	requireOpcode(env, logs, 10, vm.RETURNDATACOPY, nil, nil, uint64Bytes(32))
	requireOpcode(env, logs, 11, vm.DELEGATECALL, skipStack, storage[:], nil, innerSize, nil, nil)
	requireOpcode(env, logs, 19, vm.STATICCALL, skipStack, storage[:], nil, innerSize, nil, nil)
}

func testRunStylusOpcodeTraceCreate(env *systest.Env) {
	factory := env.L2.DeployWasm("Owner", systest.RustProgram("create"))
	zeroL1Price(env)
	storageCode := env.L2.CodeAt(env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("storage")), nil)
	initCode := program.New().ReturnViaCodeCopy(storageCode).Bytes()
	endowment := testhelpers.RandomCallValue(1e5)
	salt := testhelpers.RandomHash()
	// The factory's first CREATE uses its nonce 1.
	create1Address := crypto.CreateAddress(factory, 1)
	create2Address := crypto.CreateAddress2(factory, salt, crypto.Keccak256(initCode))

	create1Args := slices.Concat([]byte{0x01}, common.BigToHash(endowment).Bytes(), initCode)
	logs := traceProgramTx(env, factory, endowment, create1Args, false)
	requireResult(env, logs, 10, vm.CREATE, create1Address[:], endowment.Bytes(), nil, uint64Bytes(len(initCode)))

	create2Args := slices.Concat([]byte{0x02}, common.BigToHash(endowment).Bytes(), salt[:], initCode)
	logs = traceProgramTx(env, factory, endowment, create2Args, false)
	requireResult(env, logs, 10, vm.CREATE2, create2Address[:], endowment.Bytes(), nil, uint64Bytes(len(initCode)), salt[:])
}

// testRunStylusOpcodeTraceEquivalence asserts that a Stylus program's recursive call traces
// the same basic opcodes, with the same stacks, as its Solidity equivalent.
func testRunStylusOpcodeTraceEquivalence(env *systest.Env) {
	key, value := testhelpers.RandomHash(), testhelpers.RandomHash()
	// Stylus drops a load that follows a store to the same slot, so the load goes first.
	args := multicallAppendStore(multicallAppendLoad(multicallEmptyArgs(), key, true), key, value, true, false)

	wasmMulticall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	wasmLogs := traceProgramTx(env, wasmMulticall, nil, argsForMulticall(vm.CALL, wasmMulticall, nil, args), false)
	evmMulticall := deployLocalgen(env, localgen.DeployMultiCallTest)
	evmLogs := traceProgramTx(env, evmMulticall, nil, argsForMulticall(vm.CALL, evmMulticall, nil, args), false)

	argsSize, returnSize := uint64Bytes(len(args)), uint64Bytes(0x20)
	topic := common.Hex2Bytes("6ab08a9a891703dcd5859f8e8328215fef6d9f250e7d58267bee45aabaee2fa8")
	callStack := func(callee common.Address) [][]byte {
		return [][]byte{skipStack, callee[:], nil, skipStack, argsSize, skipStack, nil}
	}
	requireOpcode(env, wasmLogs, 3, vm.CALL, callStack(wasmMulticall)...)
	evmIndex := nextOpcode(env, evmLogs, 0, vm.CALL, 1)
	requireOpcode(env, evmLogs, evmIndex, vm.CALL, callStack(evmMulticall)...)
	// Each opcode must follow the one before it in the Solidity trace too.
	for _, tc := range []struct {
		wasmIndex int
		depth     int
		op        vm.OpCode
		stack     [][]byte
	}{
		{5, 2, vm.SLOAD, [][]byte{key[:]}},
		{7, 2, vm.LOG1, [][]byte{skipStack, uint64Bytes(0x60), topic}},
		{8, 2, vm.SSTORE, [][]byte{key[:], value[:]}},
		{10, 2, vm.RETURN, [][]byte{skipStack, returnSize}},
		// The SDK reads the return data size before copying it, which moves the outer
		// RETURN two opcodes later.
		{14, 1, vm.RETURN, [][]byte{skipStack, returnSize}},
	} {
		requireOpcode(env, wasmLogs, tc.wasmIndex, tc.op, tc.stack...)
		evmIndex = nextOpcode(env, evmLogs, evmIndex+1, tc.op, tc.depth)
		requireOpcode(env, evmLogs, evmIndex, tc.op, tc.stack...)
	}
}

// nextOpcode returns the index of the first op at depth in logs, starting at from.
// Solidity's traces are searched rather than indexed, because the index moves with the compiler.
func nextOpcode(env *systest.Env, logs []arbtest.StructLogRes, from int, op vm.OpCode, depth int) int {
	index := slices.IndexFunc(logs[from:], func(l arbtest.StructLogRes) bool { return l.Op == op.String() && l.Depth == depth })
	env.True(index >= 0, "%v at depth %d after struct log %d", op, depth, from)
	return from + index
}

func testRunStylusHugeWriteResultTrace(env *systest.Env) {
	writeResultLen := env.L2.DeployWasm("Owner", systest.WatProgram("write-result-len"))
	const returnSize = math.MaxUint16 + 1
	logs := traceProgramTx(env, writeResultLen, nil, binary.LittleEndian.AppendUint32(nil, returnSize), false)
	requireOpcode(env, logs, 3, vm.RETURN, nil, uint32Bytes(returnSize))
}

// traceProgramTx sends data to contract and returns the tx's struct-logger trace.
func traceProgramTx(env *systest.Env, contract common.Address, value *big.Int, data []byte, reverts bool) []arbtest.StructLogRes {
	tx := env.L2.Info.PrepareTxTo("Owner", &contract, env.L2.Info.TransferGas, value, data)
	env.L2.SendTx(tx)
	if reverts {
		env.L2.EnsureTxFailed(tx)
	} else {
		env.L2.EnsureTxSucceeded(tx)
	}
	return structLogs(env, tx)
}

// requireResult asserts that logs[index] is op with stack and that the next opcode pops
// result, which is how a hostio's return value shows in the trace.
func requireResult(env *systest.Env, logs []arbtest.StructLogRes, index int, op vm.OpCode, result []byte, stack ...[]byte) {
	requireOpcode(env, logs, index, op, stack...)
	requireOpcode(env, logs, index+1, vm.POP, result)
}

// requireOpcode asserts that logs[index] is op and that its stack, top first, holds stack.
// A nil entry is zero, and skipStack skips the entry.
func requireOpcode(env *systest.Env, logs []arbtest.StructLogRes, index int, op vm.OpCode, stack ...[]byte) {
	if index >= len(logs) || logs[index].Op != op.String() {
		// The indices move whenever the SDK adds a hostio call, so show where the opcodes went.
		ops := make([]string, 0, min(len(logs), 100))
		for _, l := range logs[:min(len(logs), 100)] {
			ops = append(ops, fmt.Sprintf("%d:%s", l.Depth, l.Op))
		}
		env.Logf("struct logs as depth:opcode: %s", strings.Join(ops, " "))
	}
	env.True(index < len(logs), "struct log %d of %d", index, len(logs))
	log := logs[index]
	env.Equal(op.String(), log.Op, "opcode at struct log %d", index)
	var logStack []string
	if log.Stack != nil {
		logStack = *log.Stack
	}
	env.True(len(stack) <= len(logStack), "%v at struct log %d has %d stack values, want %d", op, index, len(logStack), len(stack))
	for i, want := range stack {
		if bytes.Equal(want, skipStack) {
			continue
		}
		env.Equal(uint256.NewInt(0).SetBytes(want).Hex(), logStack[len(logStack)-1-i], "%v at struct log %d, stack value %d", op, index, i)
	}
}

func uint64Bytes(v int) []byte {
	// #nosec G115 -- sizes in these tests are small and positive
	return arbmath.UintToBytes(uint64(v))
}

func uint32Bytes(v int) []byte {
	// #nosec G115 -- sizes in these tests are small and positive
	return arbmath.Uint32ToBytes(uint32(v))
}
