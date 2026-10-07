// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/solgen/go/localgen"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

const inkPerGas = 10000

// gasComparisonTests compare each hostio's gas with its EVM opcode's, within a margin.
var gasComparisonTests = []systest.Scenario{
	systest.Test(testRunProgramSimpleCost, withInkArbOS),
	systest.Test(testRunProgramPowCost, withInkArbOS),
	systest.Test(testRunProgramStorageCost, systest.MinArbOS(params.ArbosVersion_StylusChargingFixes)),
	systest.Test(testRunProgramLogCost, withInkArbOS),
	systest.Test(testRunProgramCallCost, withInkArbOS),
	systest.Test(testRunProgramCreateCost, withInkArbOS),
	systest.Test(testRunProgramKeccakCost, withInkArbOS),
}

func testRunProgramSimpleCost(env *systest.Env) {
	stylusProgram := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	evmProgram := deployLocalgen(env, localgen.DeployHostioTest)
	other := env.L2.DeployWasm("Owner", systest.RustProgram("storage"))
	matchSnake := regexp.MustCompile("_[a-z]")

	for _, tc := range []struct {
		hostio  string
		opcode  vm.OpCode
		args    []any
		maxDiff float64
		sum     bool
	}{
		{hostio: "exit_early", opcode: vm.STOP},
		{hostio: "transient_load_bytes32", opcode: vm.TLOAD, args: []any{common.HexToHash("dead")}},
		{hostio: "transient_store_bytes32", opcode: vm.TSTORE, args: []any{common.HexToHash("dead"), common.HexToHash("beef")}},
		{hostio: "return_data_size", opcode: vm.RETURNDATASIZE, maxDiff: 1.5},
		{hostio: "account_balance", opcode: vm.BALANCE, args: []any{env.L2.Info.GetAddress("Owner")}},
		{hostio: "account_code", opcode: vm.EXTCODECOPY, args: []any{other}},
		{hostio: "account_code_size", opcode: vm.EXTCODESIZE, args: []any{other}, maxDiff: 0.3},
		{hostio: "account_codehash", opcode: vm.EXTCODEHASH, args: []any{other}},
		{hostio: "evm_gas_left", opcode: vm.GAS, maxDiff: 1.5},
		{hostio: "evm_ink_left", opcode: vm.GAS, maxDiff: 1.5},
		{hostio: "block_basefee", opcode: vm.BASEFEE, maxDiff: 0.5},
		{hostio: "chainid", opcode: vm.CHAINID, maxDiff: 1.5},
		{hostio: "block_coinbase", opcode: vm.COINBASE, maxDiff: 0.5},
		{hostio: "block_gas_limit", opcode: vm.GASLIMIT, maxDiff: 1.5},
		{hostio: "block_number", opcode: vm.NUMBER, maxDiff: 1.5},
		{hostio: "block_timestamp", opcode: vm.TIMESTAMP, maxDiff: 1.5},
		{hostio: "contract_address", opcode: vm.ADDRESS, maxDiff: 0.5},
		{hostio: "math_div", opcode: vm.DIV, args: []any{big.NewInt(1), big.NewInt(3)}},
		{hostio: "math_mod", opcode: vm.MOD, args: []any{big.NewInt(1), big.NewInt(3)}},
		{hostio: "math_add_mod", opcode: vm.ADDMOD, args: []any{big.NewInt(1), big.NewInt(3), big.NewInt(5)}, maxDiff: 0.7},
		{hostio: "math_mul_mod", opcode: vm.MULMOD, args: []any{big.NewInt(1), big.NewInt(3), big.NewInt(5)}, maxDiff: 0.7},
		{hostio: "msg_sender", opcode: vm.CALLER, maxDiff: 0.5},
		{hostio: "msg_value", opcode: vm.CALLVALUE, maxDiff: 0.5, sum: true},
		{hostio: "tx_gas_price", opcode: vm.GASPRICE, maxDiff: 0.5},
		{hostio: "tx_ink_price", opcode: vm.GASPRICE, maxDiff: 1.5, sum: true},
		{hostio: "tx_origin", opcode: vm.ORIGIN, maxDiff: 0.5},
	} {
		method := matchSnake.ReplaceAllStringFunc(tc.hostio, func(s string) string {
			return strings.ToUpper(strings.TrimPrefix(s, "_"))
		})
		requireGasClose(env, evmProgram, stylusProgram, hostioTestCalldata(env, method, tc.args...), nil,
			gasPair{opcode: tc.opcode, hostio: tc.hostio, maxDiff: tc.maxDiff, sum: tc.sum})
	}
}

func testRunProgramPowCost(env *systest.Env) {
	stylusProgram := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))

	for _, exponentBytes := range []uint{1, 2, 10, 32} {
		exponent := new(big.Int).Lsh(big.NewInt(1), exponentBytes*8-1)
		ink := traceHostioInk(env, stylusProgram, hostioTestCalldata(env, "mathPow", big.NewInt(1), exponent), nil)["math_pow"]
		env.Len(ink, 1, "math_pow calls")
		// math_pow costs far less than EXP, so it's held to its own expected cost instead.
		expected := 2.652 + 1.75*float64(exponentBytes+1)
		requireWithinPercent(env, float64(ink[0])/inkPerGas, expected, 0.001, fmt.Sprintf("math_pow with a %d-byte exponent", exponentBytes))
	}
}

func testRunProgramStorageCost(env *systest.Env) {
	stylusMulticall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	evmMulticall := deployLocalgen(env, localgen.DeployMultiCallTest)

	read, writeA, writeB, writeZero := multicallEmptyArgs(), multicallEmptyArgs(), multicallEmptyArgs(), multicallEmptyArgs()
	for range 42 {
		slot := testhelpers.RandomHash()
		read = multicallAppendLoad(read, slot, false)
		writeA = multicallAppendStore(writeA, slot, testhelpers.RandomHash(), false, false)
		writeB = multicallAppendStore(writeB, slot, testhelpers.RandomHash(), false, false)
		writeZero = multicallAppendStore(writeZero, slot, common.Hash{}, false, false)
	}
	write := gasPair{opcode: vm.SSTORE, hostio: "storage_flush_cache", sum: true}
	load := gasPair{opcode: vm.SLOAD, hostio: "storage_load_bytes32", sum: true}

	// The cases run in order, so each one sees the slots the one before it left.
	for _, tc := range []struct {
		args []byte
		pair gasPair
	}{
		{writeA, write},
		{read, load},
		{writeB, write},
		{writeZero, write},
		{read, load},
		{writeA, write},
	} {
		requireGasClose(env, evmMulticall, stylusMulticall, tc.args, nil, tc.pair)
	}
}

func testRunProgramLogCost(env *systest.Env) {
	stylusProgram := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	evmProgram := deployLocalgen(env, localgen.DeployHostioTest)

	for topics := range int8(5) {
		for _, dataSize := range []uint64{10, 100, 1000} {
			args := []any{testhelpers.RandomSlice(dataSize), topics}
			for range 4 {
				args = append(args, testhelpers.RandomHash())
			}
			requireGasClose(env, evmProgram, stylusProgram, hostioTestCalldata(env, "emitLog", args...), nil, gasPair{opcode: vm.LOG0 + vm.OpCode(topics), hostio: "emit_log"})
		}
	}
}

func testRunProgramCallCost(env *systest.Env) {
	stylusMulticall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	evmMulticall := deployLocalgen(env, localgen.DeployMultiCallTest)
	stylusCallee := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	evmCallee := deployLocalgen(env, localgen.DeployHostioTest)
	msgValue := hostioTestCalldata(env, "msgValue")
	burnData := burnArbGasCalldata(env)
	readReturnData := gasPair{opcode: vm.RETURNDATACOPY, hostio: "read_return_data"}

	for _, pair := range []gasPair{
		{opcode: vm.CALL, hostio: "call_contract"},
		{opcode: vm.DELEGATECALL, hostio: "delegate_call_contract"},
		{opcode: vm.STATICCALL, hostio: "static_call_contract"},
	} {
		requireGasClose(env, evmMulticall, stylusMulticall, argsForMulticall(pair.opcode, types.ArbosTestAddress, nil, burnData), nil, pair)
		requireGasClose(env, evmMulticall, stylusMulticall, argsForMulticall(pair.opcode, evmCallee, nil, msgValue), nil, pair, readReturnData)
		requireGasClose(env, evmMulticall, stylusMulticall, argsForMulticall(pair.opcode, stylusCallee, nil, msgValue), nil, pair, readReturnData)
		repeated := multicallEmptyArgs()
		for range 9 {
			repeated = multicallAppend(repeated, pair.opcode, evmCallee, msgValue)
		}
		requireGasClose(env, evmMulticall, stylusMulticall, repeated, nil, pair)
	}
	value := big.NewInt(1000)
	requireGasClose(env, evmMulticall, stylusMulticall, argsForMulticall(vm.CALL, evmCallee, value, msgValue), value, gasPair{opcode: vm.CALL, hostio: "call_contract"})
}

func testRunProgramCreateCost(env *systest.Env) {
	stylusCreate := env.L2.DeployWasm("Owner", systest.RustProgram("create"))
	evmCreate := deployLocalgen(env, localgen.DeployCreateTest)
	initCode := common.FromHex(localgen.ProgramTestMetaData.Bin)
	var endowment common.Hash
	salt := common.HexToHash("beef")

	requireGasClose(env, evmCreate, stylusCreate, slices.Concat([]byte{0x01}, endowment[:], initCode), nil, gasPair{opcode: vm.CREATE, hostio: "create1"})
	requireGasClose(env, evmCreate, stylusCreate, slices.Concat([]byte{0x02}, endowment[:], salt[:], initCode), nil, gasPair{opcode: vm.CREATE2, hostio: "create2"})
}

func testRunProgramKeccakCost(env *systest.Env) {
	stylusProgram := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	evmProgram := deployLocalgen(env, localgen.DeployHostioTest)
	zeroL1Price(env)

	for _, size := range []uint64{10, 100, 1000, 10000} {
		preimage := testhelpers.RandomSlice(size)
		preimage[len(preimage)-1] = 0
		// Stylus's keccak charges far less than KECCAK256.
		requireGasClose(env, evmProgram, stylusProgram, hostioTestCalldata(env, "keccak", preimage), nil, gasPair{opcode: vm.KECCAK256, hostio: "native_keccak256", maxDiff: 2.5})
	}
}

// gasPair holds a hostio and its EVM opcode, whose gas is compared within maxDiff call
// by call or, with sum, in total.
type gasPair struct {
	opcode  vm.OpCode
	hostio  string
	maxDiff float64
	sum     bool
}

// requireGasClose sends data to both programs and asserts each pair's comparison.
func requireGasClose(env *systest.Env, evmProgram, stylusProgram common.Address, data []byte, value *big.Int, pairs ...gasPair) {
	evmGas, stylusGas := measureGas(env, evmProgram, stylusProgram, data, value)
	for _, pair := range pairs {
		opcodeGas, hostioGas := evmGas[pair.opcode], stylusGas[pair.hostio]
		env.NotEmpty(opcodeGas, "%v in the EVM trace", pair.opcode)
		if pair.sum {
			requireWithinPercent(env, total(opcodeGas), total(hostioGas), pair.maxDiff, fmt.Sprintf("%v against %s in total", pair.opcode, pair.hostio))
			continue
		}
		env.Len(hostioGas, len(opcodeGas), "%s calls against %v's %v", pair.hostio, pair.opcode, opcodeGas)
		for i := range opcodeGas {
			requireWithinPercent(env, float64(opcodeGas[i]), hostioGas[i], pair.maxDiff, fmt.Sprintf("%v against %s, call %d", pair.opcode, pair.hostio, i))
		}
	}
}

func total[T uint64 | float64](gas []T) float64 {
	sum := float64(0)
	for _, g := range gas {
		sum += float64(g)
	}
	return sum
}

// measureGas sends the same call to both programs and returns the gas each opcode and
// each hostio used, in call order.
func measureGas(env *systest.Env, evmProgram, stylusProgram common.Address, data []byte, value *big.Int) (map[vm.OpCode][]uint64, map[string][]float64) {
	txs := []*types.Transaction{
		env.L2.Info.PrepareTxTo("Owner", &evmProgram, 32_000_000, value, data),
		env.L2.Info.PrepareTxTo("Owner", &stylusProgram, 32_000_000, value, data),
	}
	env.L2.SendWaitTestTransactions(txs)

	stylusGas := map[string][]float64{}
	for hostio, inks := range hostioInkUsage(env, txs[1]) {
		for _, ink := range inks {
			stylusGas[hostio] = append(stylusGas[hostio], float64(ink)/inkPerGas)
		}
	}
	return opcodeGasUsage(env, txs[0]), stylusGas
}

// opcodeGasUsage returns the gas each opcode in tx used, by opcode and in call order.
func opcodeGasUsage(env *systest.Env, tx *types.Transaction) map[vm.OpCode][]uint64 {
	logs := structLogs(env, tx)
	usage := map[vm.OpCode][]uint64{}
	for i, log := range logs {
		op := vm.StringToOp(log.Op)
		gas := log.GasCost
		if op == vm.CALL || op == vm.STATICCALL || op == vm.DELEGATECALL || op == vm.CREATE || op == vm.CREATE2 {
			// The struct logger reports the gas a call forwards, but the stylusTracer reports
			// what the callee spent, so measure until execution returns to the caller's depth.
			returned := slices.IndexFunc(logs[i+1:], func(l arbtest.StructLogRes) bool { return l.Depth == log.Depth })
			env.True(returned >= 0, "call at struct log %d never returns to depth %d", i, log.Depth)
			gas = log.Gas - logs[i+1+returned].Gas
		}
		usage[op] = append(usage[op], gas)
	}
	return usage
}

// structLogs returns tx's opcode trace from the default struct logger.
func structLogs(env *systest.Env, tx *types.Transaction) []arbtest.StructLogRes {
	var result logger.ExecutionResult
	env.Require(env.L2.Client.Client().CallContext(env.Ctx, &result, "debug_traceTransaction", tx.Hash(), nil))
	logs := make([]arbtest.StructLogRes, len(result.StructLogs))
	for i, raw := range result.StructLogs {
		env.Require(json.Unmarshal(raw, &logs[i]))
	}
	return logs
}

// requireWithinPercent asserts that a and b differ by at most maxDiff of the smaller.
// A zero maxDiff means 25%.
func requireWithinPercent(env *systest.Env, a, b, maxDiff float64, what string) {
	if a == b {
		return
	}
	if maxDiff == 0 {
		maxDiff = 0.25
	}
	diff := max(a, b)/min(a, b) - 1
	env.True(diff <= maxDiff, "%s: %v and %v differ by %.3f, over %.3f", what, a, b, diff, maxDiff)
}
