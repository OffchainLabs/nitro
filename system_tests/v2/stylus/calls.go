// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"encoding/binary"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

var callsTests = slices.Concat(
	validatedCells("ProgramCalls", testRunProgramCalls, withStylusFloor, withMinedReverts),
	validatedCells("ProgramReturnData", testRunProgramReturnData, withStylusFloor),
	validatedCells("ProgramErrors", testRunProgramErrors, withStylusFloor, withMinedReverts),
	validatedCells("ProgramEarlyExit", testRunProgramEarlyExit, withStylusFloor),
	validatedCells("ProgramCreate", testRunProgramCreate, withStylusFloor),
	validatedCells("ProgramMath", testRunProgramMath, withStylusFloor),
	validatedCells("ProgramInfiniteLoopShouldCauseErrOutOfGas", testRunProgramInfiniteLoop, withStylusFloor),
	[]systest.Scenario{systest.Test(testRunReturnDataCost, withStylusFloor)},
)

// testRunProgramCalls checks that a Stylus program's calls, delegate calls, and static calls into
// programs, precompiles, and EOAs behave as an EVM contract's would.
func testRunProgramCalls(env *systest.Env) {
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	arbInfo, err := precompilesgen.NewArbInfo(types.ArbInfoAddress, env.L2.Client)
	env.Require(err)
	code, err := arbInfo.GetCode(nil, multicall)
	env.Require(err)
	env.Equal(env.L2.CodeAt(multicall, nil), code, "ArbInfo.GetCode")

	storage := env.L2.DeployWasm("Owner", systest.RustProgram("storage"))
	keccak := env.L2.DeployWasm("Owner", systest.RustProgram("keccak"))
	mockAddress, _ := deployProgramTest(env)
	send := func(args []byte, value *big.Int) *types.Receipt {
		tx := env.L2.Info.PrepareTxTo("Owner", &multicall, 1e9, value, args)
		env.L2.SendTx(tx)
		return env.L2.EnsureTxSucceeded(tx)
	}
	// requireRevert asserts that an eth_call reverts with exactly message, then sends the
	// call on-chain so the validator replays the revert.
	requireRevert := func(args []byte, message string) {
		_, err := env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &multicall, Data: args}, nil)
		env.True(err != nil, "call should have reverted with %q", message)
		env.Equal("execution reverted"+message, err.Error(), "revert message")
		tx := env.L2.Info.PrepareTxTo("Owner", &multicall, 1e9, nil, args)
		env.L2.SendTx(tx)
		env.L2.EnsureTxFailed(tx)
	}

	// callTree sends a depth-3 binary tree of opcode calls whose leaves each write a random
	// slot, and returns the slots written.
	callTree := func(opcode vm.OpCode) map[common.Hash]common.Hash {
		slots := map[common.Hash]common.Hash{}
		var node func(level uint) []byte
		node = func(level uint) []byte {
			args := multicallEmptyArgs()
			for range 2 {
				if level == 0 {
					key, value := testhelpers.RandomHash(), testhelpers.RandomHash()
					slots[key] = value
					args = multicallAppend(args, opcode, storage, argsForStorageWrite(key, value))
				} else {
					args = multicallAppend(args, opcode, multicall, node(level-1))
				}
			}
			return args
		}
		send(node(2), nil)
		return slots
	}
	requireStorage := func(contract common.Address, slots map[common.Hash]common.Hash) {
		for key, value := range slots {
			stored, err := env.L2.Client.StorageAt(env.Ctx, contract, key, nil)
			env.Require(err)
			env.Equal(value, common.BytesToHash(stored), "slot %v of %v", key, contract)
		}
	}
	slots := callTree(vm.CALL)
	requireStorage(storage, slots)
	requireStorage(multicall, callTree(vm.DELEGATECALL))

	reads := multicallEmptyArgs()
	var expected []byte
	for key, value := range slots {
		reads = multicallAppend(reads, vm.STATICCALL, storage, argsForStorageRead(key))
		expected = append(expected, value[:]...)
	}
	env.Equal(expected, env.L2.CallContract(ethereum.CallMsg{To: &multicall, Data: reads}, nil), "static call results")
	send(reads, nil)

	// A static call can't write.
	write := argsForStorageWrite(testhelpers.RandomHash(), testhelpers.RandomHash())
	requireRevert(argsForMulticall(vm.STATICCALL, storage, nil, write), "")

	burnArbGas, _ := util.NewCallParser(precompilesgen.ArbosTestABI, "burnArbGas")
	customRevert, _ := util.NewCallParser(precompilesgen.ArbDebugABI, "customRevert")
	legacyError, _ := util.NewCallParser(precompilesgen.ArbDebugABI, "legacyError")
	callKeccak, _ := util.NewCallParser(localgen.ProgramTestABI, "callKeccak")
	pack := func(data []byte, err error) []byte {
		env.Require(err)
		return data
	}

	burn := func(gas uint64) uint64 {
		args := argsForMulticall(vm.CALL, types.ArbosTestAddress, nil, pack(burnArbGas(new(big.Int).SetUint64(gas))))
		receipt := send(args, nil)
		// The burn amount changes how many calldata bytes are zero, which changes intrinsic gas.
		return receipt.GasUsed - receipt.GasUsedForL1 - calldataGas(args)
	}
	smallGas := testhelpers.RandomUint64(2000, 8000)
	largeGas := smallGas + testhelpers.RandomUint64(2000, 8000)
	small, large := burn(smallGas), burn(largeGas)
	env.True(arbmath.Within(large-small, largeGas-smallGas, 2), "burns of %d and %d used %d and %d", smallGas, largeGas, small, large)

	spider := ": error Custom(32, This spider family wards off bugs: /\\oo/\\ //\\(oo)//\\ /\\oo/\\, true)"
	requireRevert(argsForMulticall(vm.CALL, types.ArbDebugAddress, nil, pack(customRevert(uint64(32)))), spider)
	requireRevert(argsForMulticall(vm.CALL, types.ArbDebugAddress, nil, pack(legacyError())), "")

	keccakArgs := append([]byte{0x01}, []byte(spider)...)
	send(argsForMulticall(vm.CALL, mockAddress, nil, pack(callKeccak(keccak, keccakArgs))), nil)

	eoa := testhelpers.RandomAddress()
	value := testhelpers.RandomCallValue(1e12)
	send(argsForMulticall(vm.CALL, eoa, value, nil), value)
	env.EqualBig(value, env.L2.BalanceAt(eoa), "balance sent to an EOA")
	balance, err := arbInfo.GetBalance(nil, eoa)
	env.Require(err)
	env.EqualBig(value, balance, "ArbInfo.GetBalance")
}

// testRunProgramReturnData checks that a program reads slices of its last call's return data, clamped
// to the data's length.
func testRunProgramReturnData(env *systest.Env) {
	readReturnData := env.L2.DeployWasm("Owner", systest.RustProgram("read-return-data"))
	for _, tc := range []struct{ callType, offset, size, expectedSize, count uint32 }{
		{1, 0, 5, 4, 2}, {1, 0, 1, 1, 2}, {1, 5, 1, 0, 2}, {1, 0, 0, 0, 2}, {1, 0, 4, 4, 2},
		{2, 0, 5, 4, 1}, {2, 0, 1, 1, 1}, {2, 5, 1, 0, 1}, {2, 0, 0, 0, 1}, {2, 0, 4, 4, 1},
	} {
		var args []byte
		for _, field := range []uint32{tc.callType, tc.offset, tc.size, tc.expectedSize, tc.count} {
			args = binary.BigEndian.AppendUint32(args, field)
		}
		requireCall(env, readReturnData, append(args, 0, 1, 2, 3), "")
	}
}

// testRunProgramErrors checks that a program's failure reverts its transaction, even 32 calls deep.
func testRunProgramErrors(env *systest.Env) {
	fallible := env.L2.DeployWasm("Owner", systest.RustProgram("fallible"))
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))

	tx := env.L2.Info.PrepareTxTo("Owner", &fallible, env.L2.Info.TransferGas, nil, []byte{0x01})
	env.L2.SendTx(tx)
	env.L2.EnsureTxSucceeded(tx)
	tx = env.L2.Info.PrepareTxTo("Owner", &fallible, env.L2.Info.TransferGas, nil, []byte{0x00})
	env.L2.SendTx(tx)
	env.L2.EnsureTxFailed(tx)

	// A failure deep in nested calls unwinds cleanly.
	var args []byte
	for range 32 {
		args = argsForMulticall(vm.CALL, multicall, nil, args)
	}
	tx = env.L2.Info.PrepareTxTo("Owner", &multicall, 1e9, nil, args)
	env.L2.SendTx(tx)
	env.L2.EnsureTxFailed(tx)
}

// testRunProgramEarlyExit checks that a program exiting early returns its revert data, and that a
// panic returns none.
func testRunProgramEarlyExit(env *systest.Env) {
	early := env.L2.DeployWasm("Owner", systest.WatProgram("exit-early/exit-early"))
	panicking := env.L2.DeployWasm("Owner", systest.WatProgram("exit-early/panic-after-write"))
	_, mock := deployProgramTest(env)
	data := append([]byte{0x01}, []byte("private key: https://www.youtube.com/watch?v=dQw4w9WgXcQ")...)

	auth := env.L2.TransactOpts("Owner")
	tx, err := mock.CheckRevertData(&auth, early, data, data)
	ensure(env, tx, err)
	// A panic discards the data the program wrote.
	tx, err = mock.CheckRevertData(&auth, panicking, data, []byte{})
	ensure(env, tx, err)
}

// testRunProgramCreate checks that a program's CREATE and CREATE2 deploy a funded program at the
// expected address, and that a reverting constructor's data reaches the caller.
func testRunProgramCreate(env *systest.Env) {
	factory := env.L2.DeployWasm("Owner", systest.RustProgram("create"))
	storageCode := env.L2.CodeAt(env.L2.DeployUnactivatedWasm("Owner", systest.RustProgram("storage")), nil)
	initCode := program.New().ReturnViaCodeCopy(storageCode).Bytes()
	endowment := testhelpers.RandomCallValue(1e12)
	endowmentWord := common.BigToHash(endowment).Bytes()
	salt := testhelpers.RandomHash()

	create := func(args []byte, want common.Address, activate bool) {
		tx := env.L2.Info.PrepareTxTo("Owner", &factory, 1e9, endowment, args)
		env.L2.SendTx(tx)
		factoryLogs := testhelpers.LogsFrom(env.L2.EnsureTxSucceeded(tx).Logs, factory)
		env.Len(factoryLogs, 1, "factory logs")
		created := common.BytesToAddress(factoryLogs[0].Topics[0][:])
		env.Equal(want, created, "created address")
		env.EqualBig(endowment, env.L2.BalanceAt(created), "created program's balance")
		if activate {
			env.L2.ActivateWasm("Owner", created)
		}

		key, value := testhelpers.RandomHash(), testhelpers.RandomHash()
		requireCall(env, created, argsForStorageWrite(key, value), "")
		stored, err := env.L2.Client.StorageAt(env.Ctx, created, key, nil)
		env.Require(err)
		env.Equal(value, common.BytesToHash(stored), "created program's storage")
	}
	// The factory's first CREATE uses its nonce 1.
	create(slices.Concat([]byte{0x01}, endowmentWord, initCode), crypto.CreateAddress(factory, 1), true)
	// Activation is by codehash, so the CREATE2 copy runs without its own.
	create(slices.Concat([]byte{0x02}, endowmentWord, salt[:], initCode),
		crypto.CreateAddress2(factory, salt, crypto.Keccak256(initCode)), false)

	revertData := []byte("✌(✰‿✰)✌ ┏(✰‿✰)┛ ┗(✰‿✰)┓ ┗(✰‿✰)┛ ┏(✰‿✰)┓ ✌(✰‿✰)✌")
	revertCode := program.New().Mstore(revertData, 0).Push(len(revertData)).Push(0).Op(vm.REVERT).Bytes()
	revertArgs := slices.Concat([]byte{0x01}, endowmentWord, revertCode)
	_, mock := deployProgramTest(env)
	auth := env.L2.TransactOpts("Owner")
	auth.Value = endowment
	tx, err := mock.CheckRevertData(&auth, factory, revertArgs, revertData)
	ensure(env, tx, err)
}

// testRunProgramMath checks that the math program's results match what the EVM computes.
func testRunProgramMath(env *systest.Env) {
	math := env.L2.DeployWasm("Owner", systest.RustProgram("math"))
	_, mock := deployProgramTest(env)
	auth := env.L2.TransactOpts("Owner")
	tx, err := mock.MathTest(&auth, math)
	ensure(env, tx, err)
}

// testRunProgramInfiniteLoop checks that a program looping forever runs out of gas.
func testRunProgramInfiniteLoop(env *systest.Env) {
	user := env.L2.DeployWasm("Owner", systest.WatProgram("../../prover/test-cases/user"))
	// Four bytes of input select the program's infinite loop.
	tx := env.L2.Info.PrepareTxTo("Owner", &user, 1_000_000, nil, make([]byte, 4))
	env.L2.SendTx(tx)
	receipt := env.L2.EnsureTxFailed(tx)
	env.ErrorContains(arbutil.DetailTxError(env.Ctx, env.L2.Client, tx, receipt), vm.ErrOutOfGas.Error())
}

// testRunReturnDataCost asserts that returning data from Stylus costs about what the EVM
// charges from ArbOS 31, and a different amount before.
func testRunReturnDataCost(env *systest.Env) {
	setInkPrice(env, 10000)
	returnSize := big.NewInt(1024 * 1024)
	returnSizeBytes := arbmath.U256Bytes(returnSize)
	estimate := func(to common.Address) uint64 {
		msg := ethereum.CallMsg{To: &to, Data: returnSizeBytes, SkipL1Charging: true}
		env.Equal(int(returnSize.Int64()), len(env.L2.CallContract(msg, nil)), "return data size")
		return env.L2.EstimateGas(msg)
	}

	stylusGas := estimate(env.L2.DeployWasm("Owner", systest.WatProgram("return-size")))
	evmCode := slices.Concat([]byte{byte(vm.PUSH32)}, returnSizeBytes, []byte{byte(vm.PUSH0), byte(vm.RETURN)})
	evmGas := estimate(env.L2.DeployCode("Owner", evmCode))

	// The EVM's PUSH32 and PUSH0 cost a few gas that Stylus doesn't spend.
	similar := max(stylusGas, evmGas)-min(stylusGas, evmGas) <= 100
	statedb, err := env.L2.ExecNode.Backend.BlockChain().State()
	env.Require(err)
	state, err := arbosState.OpenSystemArbosState(statedb, nil, true)
	env.Require(err)
	if state.ArbOSVersion() >= params.ArbosVersion_StylusFixes {
		env.True(similar, "Stylus used %d gas returning data and the EVM %d", stylusGas, evmGas)
	} else {
		env.True(!similar, "Stylus used %d gas returning data and the EVM %d before the fix", stylusGas, evmGas)
	}
}

// calldataGas is the intrinsic gas a transaction pays for its calldata.
func calldataGas(data []byte) uint64 {
	gas := uint64(0)
	for _, b := range data {
		if b == 0 {
			gas += params.TxDataZeroGas
		} else {
			gas += params.TxDataNonZeroGasEIP2028
		}
	}
	return gas
}
