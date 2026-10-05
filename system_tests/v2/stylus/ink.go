// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

const (
	hostioInk uint64 = 8400
	ptrInk    uint64 = 5040
	evmAPIInk uint64 = 59673
)

// inkTests pin each hostio's exact ink cost, so a change to hostio pricing fails here.
var inkTests = []systest.Scenario{
	systest.Test(testRunSimpleInkUsage, withInkArbOS),
	systest.Test(testRunAccountCodeInkUsage, withInkArbOS),
	systest.Test(testRunPowInkUsage, withInkArbOS),
	systest.Test(testRunStorageInkCost, withStorageMultigasArbOS),
	systest.Test(testRunLogInkUsage, withInkArbOS),
	systest.Test(testRunReturnDataInkUsage, withInkArbOS),
	systest.Test(testRunCallInkUsage, systest.MinArbOS(params.ArbosVersion_StylusFixes)),
	systest.Test(testRunCreateInkUsage, withInkArbOS),
	systest.Test(testRunKeccakInkUsage, withInkArbOS),
	systest.Test(testRunWriteResultInkUsage, withInkArbOS),
	systest.Test(testRunReadArgsInkUsage, withInkArbOS),
	systest.Test(testRunMsgReentrantInkUsage, withInkArbOS),
	systest.Test(testRunStorageCacheBytes32InkUsage, withInkArbOS),
	systest.Test(testRunPayForMemoryGrowInkUsage, withInkArbOS),
}

var withInkArbOS = systest.MinArbOS(params.ArbosVersion_Stylus)

// Receipts record multigas at every ArbOS version, which systest checks against gas used.
// Before ArbOS 32 (StylusChargingFixes), storage_flush_cache doesn't charge for the trie
// write, but the receipt's multigas still includes that write's cost.
var withStorageMultigasArbOS = systest.MinArbOS(params.ArbosVersion_StylusChargingFixes)

func testRunSimpleInkUsage(env *systest.Env) {
	hostioTest := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	other := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	matchSnake := regexp.MustCompile("_[a-z]")

	for _, tc := range []struct {
		hostio      string
		args        []any
		expectedInk []uint64
	}{
		{hostio: "exit_early", expectedInk: []uint64{0}},
		{hostio: "transient_load_bytes32", args: []any{common.HexToHash("dead")}, expectedInk: []uint64{hostioInk + 2*ptrInk + evmAPIInk + 1000000}},
		{hostio: "transient_store_bytes32", args: []any{common.HexToHash("dead"), common.HexToHash("beef")}, expectedInk: []uint64{hostioInk + 2*ptrInk + evmAPIInk + 1000000}},
		{hostio: "return_data_size", expectedInk: []uint64{hostioInk}},
		{hostio: "account_balance", args: []any{env.L2.Info.GetAddress("Owner")}, expectedInk: []uint64{hostioInk + 2*ptrInk + evmAPIInk + 1000000}},
		{hostio: "account_code_size", args: []any{other}, expectedInk: []uint64{33068073}},
		{hostio: "account_codehash", args: []any{other}, expectedInk: []uint64{26078153}},
		{hostio: "evm_gas_left", expectedInk: []uint64{hostioInk}},
		{hostio: "evm_ink_left", expectedInk: []uint64{hostioInk}},
		{hostio: "block_basefee", expectedInk: []uint64{hostioInk + ptrInk}},
		{hostio: "chainid", expectedInk: []uint64{hostioInk}},
		{hostio: "block_coinbase", expectedInk: []uint64{hostioInk + ptrInk}},
		{hostio: "block_gas_limit", expectedInk: []uint64{hostioInk}},
		{hostio: "block_number", expectedInk: []uint64{hostioInk}},
		{hostio: "block_timestamp", expectedInk: []uint64{hostioInk}},
		{hostio: "contract_address", expectedInk: []uint64{hostioInk + ptrInk}},
		{hostio: "math_div", args: []any{big.NewInt(1), big.NewInt(3)}, expectedInk: []uint64{43520}},
		{hostio: "math_mod", args: []any{big.NewInt(1), big.NewInt(3)}, expectedInk: []uint64{43520}},
		{hostio: "math_add_mod", args: []any{big.NewInt(1), big.NewInt(3), big.NewInt(5)}, expectedInk: []uint64{49560}},
		{hostio: "math_mul_mod", args: []any{big.NewInt(1), big.NewInt(3), big.NewInt(5)}, expectedInk: []uint64{52660}},
		{hostio: "msg_sender", expectedInk: []uint64{hostioInk + ptrInk}},
		// The deny_value payability guard reads msg_value before the method body does.
		{hostio: "msg_value", expectedInk: []uint64{hostioInk + ptrInk, hostioInk + ptrInk}},
		{hostio: "tx_gas_price", expectedInk: []uint64{hostioInk + ptrInk}},
		// ink_to_gas reads the ink price a second time.
		{hostio: "tx_ink_price", expectedInk: []uint64{hostioInk, hostioInk}},
		{hostio: "tx_origin", expectedInk: []uint64{hostioInk + ptrInk}},
	} {
		method := matchSnake.ReplaceAllStringFunc(tc.hostio, func(s string) string {
			return strings.ToUpper(strings.TrimPrefix(s, "_"))
		})
		requireHostioInk(env, hostioTest, tc.hostio, tc.hostio, hostioTestCalldata(env, method, tc.args...), nil, tc.expectedInk...)
	}
}

func testRunAccountCodeInkUsage(env *systest.Env) {
	hostioTest := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	// Each value includes the program's compressed size, which depends on the dictionary
	// DeployWasm picks from the program's name.
	for _, tc := range []struct {
		program     string
		expectedInk uint64
	}{
		{"add", 33075063},
		{"memory", 33078333},
		{"return-size", 33076653},
		{"write-args", 33076203},
	} {
		other := env.L2.DeployWasm("Owner", systest.WatProgram(tc.program))
		requireHostioInk(env, hostioTest, "account_code", "account_code_"+tc.program, hostioTestCalldata(env, "accountCode", other), nil, tc.expectedInk)
	}
}

func testRunPowInkUsage(env *systest.Env) {
	hostioTest := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	for _, tc := range []struct {
		exponentBytes uint
		expectedInk   uint64
	}{
		{1, 61520},
		{2, 79020},
		{10, 219020},
		{32, 604020},
	} {
		exponent := new(big.Int).Lsh(big.NewInt(1), tc.exponentBytes*8-1)
		name := fmt.Sprintf("math_pow%d", tc.exponentBytes)
		requireHostioInk(env, hostioTest, "math_pow", name, hostioTestCalldata(env, "mathPow", big.NewInt(1), exponent), nil, tc.expectedInk)
	}
}

func testRunStorageInkCost(env *systest.Env) {
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	const store, load = "storage_flush_cache", "storage_load_bytes32"
	slot := testhelpers.RandomHash()
	storeUnflushed := func(args []byte, value common.Hash) []byte {
		return multicallAppendStore(args, slot, value, false, true)
	}
	storeFlushed := func(args []byte, value common.Hash) []byte {
		return multicallAppendStore(args, slot, value, false, false)
	}
	loadSlot := func(args []byte) []byte { return multicallAppendLoad(args, slot, false) }

	for _, tc := range []struct {
		name        string
		hostio      string
		args        []byte
		expectedInk []uint64
	}{
		{"initialWrite", store, storeUnflushed(multicallEmptyArgs(), testhelpers.RandomHash()), []uint64{221068073}},
		{"readOnce", load, loadSlot(multicallEmptyArgs()), []uint64{21068480}},
		{"readTwice", load, loadSlot(loadSlot(multicallEmptyArgs())), []uint64{21068480, 18480}},
		{"readTwiceWithFlushBetween", load, loadSlot(storeFlushed(loadSlot(multicallEmptyArgs()), testhelpers.RandomHash())), []uint64{21068480, 18480}},
		{"readTwiceWithClearBetween", load, loadSlot(multicallAppendClearCache(loadSlot(multicallEmptyArgs()))), []uint64{21068480, 1068480}},
		{"writeNonZeroedSlot", store, storeUnflushed(multicallEmptyArgs(), testhelpers.RandomHash()), []uint64{50068073}},
		{"writeTwiceWithFlushBetween", store, storeUnflushed(storeFlushed(multicallEmptyArgs(), testhelpers.RandomHash()), testhelpers.RandomHash()), []uint64{50068073, 1068073}},
		{"writeTwiceWithoutFlushBetween", store, storeUnflushed(storeUnflushed(multicallEmptyArgs(), testhelpers.RandomHash()), testhelpers.RandomHash()), []uint64{50068073}},
		{"writeZeroToNonZeroedSlot", store, storeUnflushed(multicallEmptyArgs(), common.Hash{}), []uint64{50068073}},
		{"readZero", load, loadSlot(multicallEmptyArgs()), []uint64{21068480}},
	} {
		requireHostioInk(env, multicall, tc.hostio, tc.name, tc.args, nil, tc.expectedInk...)
	}
}

func testRunLogInkUsage(env *systest.Env) {
	hostioTest := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	for _, tc := range []struct {
		topics      int8
		dataSize    uint64
		expectedInk uint64
	}{
		{0, 0, 3834454},
		{0, 10, 4634454},
		{0, 100, 11838194},
		{1, 100, 15589954},
		{2, 100, 19341714},
		{3, 100, 23093474},
		{4, 100, 26845234},
	} {
		args := []any{testhelpers.RandomSlice(tc.dataSize), tc.topics}
		for range 4 {
			args = append(args, testhelpers.RandomHash())
		}
		name := fmt.Sprintf("emitLog%dData%d", tc.topics, tc.dataSize)
		requireHostioInk(env, hostioTest, "emit_log", name, hostioTestCalldata(env, "emitLog", args...), nil, tc.expectedInk)
	}
}

func testRunReturnDataInkUsage(env *systest.Env) {
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	writeArgs := env.L2.DeployWasm("Owner", systest.WatProgram("write-args"))
	zeroL1Price(env)
	for _, tc := range []struct {
		dataSize    uint64
		expectedInk uint64
	}{
		{10, 73113},
		{100, 75153},
		{1000, 102153},
		{10000, 372153},
	} {
		args := argsForMulticall(vm.CALL, writeArgs, nil, testhelpers.RandomSlice(tc.dataSize))
		requireHostioInk(env, multicall, "read_return_data", fmt.Sprintf("read_return_data_%d", tc.dataSize), args, nil, tc.expectedInk)
	}
}

func testRunCallInkUsage(env *systest.Env) {
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	writeArgs := env.L2.DeployWasm("Owner", systest.WatProgram("write-args"))
	evmHostioTest := deployLocalgen(env, localgen.DeployHostioTest)
	msgValue := hostioTestCalldata(env, "msgValue")
	burnData := burnArbGasCalldata(env, 0)

	for _, tc := range []struct {
		hostio string
		opcode vm.OpCode
	}{
		{"call_contract", vm.CALL},
		{"delegate_call_contract", vm.DELEGATECALL},
		{"static_call_contract", vm.STATICCALL},
	} {
		requireHostioInk(env, multicall, tc.hostio, tc.hostio+"/burnGas", argsForMulticall(tc.opcode, types.ArbosTestAddress, nil, burnData), nil, 1146395)
		requireHostioInk(env, multicall, tc.hostio, tc.hostio+"/evmContract", argsForMulticall(tc.opcode, evmHostioTest, nil, msgValue), nil, 28325955)
		// Under Wasmer 7 the caller opens one page, so write-args' one-page footprint stays
		// inside the two free pages and pays no page charge.
		requireHostioInk(env, multicall, tc.hostio, tc.hostio+"/stylusContract", argsForMulticall(tc.opcode, writeArgs, nil, msgValue), nil, 118475955)
	}
	value := big.NewInt(1000)
	requireHostioInk(env, multicall, "call_contract", "call_contract/evmContractWithValue", argsForMulticall(vm.CALL, evmHostioTest, value, msgValue), value, 118325955)
}

func testRunCreateInkUsage(env *systest.Env) {
	create := env.L2.DeployWasm("Owner", systest.RustProgram("create"))
	initCode := common.FromHex(localgen.ProgramTestMetaData.Bin)
	var endowment common.Hash
	salt := common.HexToHash("beef")

	requireHostioInk(env, create, "create1", "create1", slices.Concat([]byte{0x01}, endowment[:], initCode), nil, 9544172725)
	requireHostioInk(env, create, "create2", "create2", slices.Concat([]byte{0x02}, endowment[:], salt[:], initCode), nil, 9552877765)
}

func testRunKeccakInkUsage(env *systest.Env) {
	hostioTest := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	for _, tc := range []struct {
		size        uint64
		expectedInk uint64
	}{
		{10, 121800},
		{100, 163800},
		{1000, 751800},
	} {
		preimage := testhelpers.RandomSlice(tc.size)
		preimage[len(preimage)-1] = 0
		requireHostioInk(env, hostioTest, "native_keccak256", fmt.Sprintf("keccak%d", tc.size), hostioTestCalldata(env, "keccak", preimage), nil, tc.expectedInk)
	}
}

func testRunWriteResultInkUsage(env *systest.Env) {
	hostioTest := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	// A returned uint256 array carries a 32-byte offset and a 32-byte length.
	const arrayOverhead = uint64(32 + 32)

	requireHostioInk(env, hostioTest, "write_result", "write_result_empty", hostioSelectorCalldata("writeResultEmpty()"), nil, hostioInk+16381*2)
	for _, elements := range []uint64{10000, 0} {
		data := hostioSelectorCalldata("writeResult(uint256)", elements)
		expectedInk := hostioInk + (16381+55*(32*elements+arrayOverhead-32))*2
		requireHostioInk(env, hostioTest, "write_result", fmt.Sprintf("write_result_%d", elements), data, nil, expectedInk)
	}
}

func testRunReadArgsInkUsage(env *systest.Env) {
	hostioTest := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	const selectorSize = uint64(4)

	requireHostioInk(env, hostioTest, "read_args", "read_args_0", hostioSelectorCalldata("readArgsNoArgs()"), nil, hostioInk+ptrInk)
	requireHostioInk(env, hostioTest, "read_args", "read_args_1", hostioSelectorCalldata("readArgsOneArg(uint256)", 1), nil,
		hostioInk+ptrInk+30*(32+selectorSize-32))
	requireHostioInk(env, hostioTest, "read_args", "read_args_3", hostioSelectorCalldata("readArgsThreeArgs(uint256,uint256,uint256)", 1, 2, 3), nil,
		hostioInk+ptrInk+30*(3*32+selectorSize-32))
}

func testRunMsgReentrantInkUsage(env *systest.Env) {
	hostioTest := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	requireHostioInk(env, hostioTest, "msg_reentrant", "msg_reentrant", hostioSelectorCalldata("writeResultEmpty()"), nil, hostioInk)
}

func testRunStorageCacheBytes32InkUsage(env *systest.Env) {
	hostioTest := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	requireHostioInk(env, hostioTest, "storage_cache_bytes32", "storage_cache_bytes32", hostioSelectorCalldata("storageCacheBytes32()"), nil,
		hostioInk+2*ptrInk)
}

func testRunPayForMemoryGrowInkUsage(env *systest.Env) {
	hostioTest := env.L2.DeployWasm("Owner", systest.RustProgram("hostio-test"))
	// The allocator also grows by zero pages before the requested grow.
	requireHostioInk(env, hostioTest, "pay_for_memory_grow", "pay_for_memory_grow_100", hostioSelectorCalldata("payForMemoryGrow(uint256)", 100), nil,
		hostioInk, 9320660000)
	requireHostioInk(env, hostioTest, "pay_for_memory_grow", "pay_for_memory_grow_0", hostioSelectorCalldata("payForMemoryGrow(uint256)", 0), nil,
		hostioInk, hostioInk)
}

// requireHostioInk sends data to program and asserts the ink each call to hostio
// costs, in call order, as the stylusTracer reports it.
func requireHostioInk(env *systest.Env, program common.Address, hostio, name string, data []byte, value *big.Int, expectedInk ...uint64) {
	traced := traceHostioInk(env, program, data, value)
	env.Equal(expectedInk, traced[hostio], "%s: ink per %s call, traced %v", name, hostio, traced)
}

// traceHostioInk sends data to program and returns the ink each hostio call cost.
func traceHostioInk(env *systest.Env, program common.Address, data []byte, value *big.Int) map[string][]uint64 {
	tx := env.L2.Info.PrepareTxTo("Owner", &program, 32_000_000, value, data)
	env.L2.SendTx(tx)
	env.L2.EnsureTxSucceeded(tx)
	return hostioInkUsage(env, tx)
}

// hostioInkUsage returns the ink each hostio call in tx cost, by hostio name and in call order.
func hostioInkUsage(env *systest.Env, tx *types.Transaction) map[string][]uint64 {
	usage := map[string][]uint64{}
	for _, call := range stylusTrace(env, tx.Hash(), "stylusTracer") {
		usage[call.Name] = append(usage[call.Name], call.StartInk-call.EndInk)
	}
	return usage
}

// stylusTrace returns tx's hostio trace under tracer, a tracer name or JS tracer source.
func stylusTrace(env *systest.Env, tx common.Hash, tracer string) []gethexec.HostioTraceInfo {
	var trace []gethexec.HostioTraceInfo
	err := env.L2.Client.Client().CallContext(env.Ctx, &trace, "debug_traceTransaction", tx, map[string]string{"tracer": tracer})
	env.Require(err, "trace of %v", tx)
	return trace
}

func burnArbGasCalldata(env *systest.Env, gas uint64) []byte {
	burnArbGas, _ := util.NewCallParser(precompilesgen.ArbosTestABI, "burnArbGas")
	data, err := burnArbGas(new(big.Int).SetUint64(gas))
	env.Require(err)
	return data
}

func hostioTestCalldata(env *systest.Env, method string, args ...any) []byte {
	pack, _ := util.NewCallParser(localgen.HostioTestABI, method)
	data, err := pack(args...)
	env.Require(err)
	return data
}

// hostioSelectorCalldata encodes a call to a hostio-test method that the HostioTest
// interface doesn't declare.
func hostioSelectorCalldata(signature string, args ...uint64) []byte {
	data := crypto.Keccak256([]byte(signature))[:4]
	for _, arg := range args {
		data = append(data, common.LeftPadBytes(binary.BigEndian.AppendUint64(nil, arg), 32)...)
	}
	return data
}

// zeroL1Price sets the L1 price to zero, so a tx with thousands of bytes of calldata
// fits a 32M gas limit on the L2-only chain.
func zeroL1Price(env *systest.Env) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	tx, err := arbOwner.SetL1PricePerUnit(&auth, common.Big0)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
}

func deployLocalgen[C any](env *systest.Env, deploy func(*bind.TransactOpts, bind.ContractBackend) (common.Address, *types.Transaction, C, error)) common.Address {
	auth := env.L2.TransactOpts("Owner")
	address, tx, _, err := deploy(&auth, env.L2.Client)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	return address
}
