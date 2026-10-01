// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"encoding/binary"
	"encoding/json"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

var withStylusV2 = systest.WithArbOS(params.ArbosVersion_51)

// withLongCallTimeout raises the eth_call timeout from its 5s default, which flaked the v1
// program tests on CI.
var withLongCallTimeout = systest.WithExecConfigOverride(func(c *gethexec.Config) { c.RPC.RPCEVMTimeout = 30 * time.Second })

var storageMemoryTests = slices.Concat(
	// Mixing transient and persistent Stylus storage writes mismatches multigas before ArbOS 32.
	validatedCells("ProgramTransientStorage", testRunProgramTransientStorage, systest.MinArbOS(params.ArbosVersion_StylusChargingFixes)),
	validatedCells("ProgramLogs", testRunProgramLogs, withStylusFloor, withRevertsMined),
	// ArbOwner.setMaxBlockGasLimit requires ArbOS 50 or later.
	validatedCells("ProgramMemory", testRunProgramMemory, systest.MinArbOS(params.ArbosVersion_50), withRevertsMined, withLongCallTimeout),
	validatedCells("ProgramMemoryGrowMachineLimit", testRunProgramMemoryGrowMachineLimit, withStylusV2, withRevertsMined, withLongCallTimeout),
	validatedCells("ProgramEvmData", testRunProgramEvmData, withStylusFloor, systest.WithPrestateTracerChecks(), withLongCallTimeout),
	[]systest.Scenario{
		systest.Test(testRunProgramSdkStorage, withStylusFloor),
		// The scenario is 65537 sequential eth_calls, which take minutes under -race.
		systest.Test(testRunProgramMemoryGrowOverflowCompatibility, withStylusV2, systest.SkipOnRace(), withLongCallTimeout),
		systest.Test(testRunProgramMemoryFillOverflow, withStylusV2),
	},
)

func testRunProgramTransientStorage(env *systest.Env) {
	storage := env.L2.DeployWasm("Owner", systest.RustProgram("storage"))
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))

	// The storage program's transient selectors are its persistent ones plus 2.
	transient := func(args []byte) []byte {
		args[0] += 2
		return args
	}
	var keys, values, stored []common.Hash
	args := argsForMulticall(vm.CALL, storage, nil, transient(argsForStorageWrite(common.Hash{}, common.Hash{})))
	for i := range 8 {
		key, value := testhelpers.RandomHash(), testhelpers.RandomHash()
		keys, values = append(keys, key), append(values, value)
		if i%2 == 0 {
			args = multicallAppend(args, vm.CALL, storage, argsForStorageWrite(key, value))
			args = multicallAppend(args, vm.CALL, storage, argsForStorageRead(key))
			stored = append(stored, value)
		} else {
			args = multicallAppend(args, vm.CALL, storage, transient(argsForStorageWrite(key, value)))
			args = multicallAppend(args, vm.CALL, storage, transient(argsForStorageRead(key)))
			stored = append(stored, common.Hash{})
		}
	}
	tx := env.L2.Info.PrepareTxTo("Owner", &multicall, env.L2.Info.TransferGas, nil, args)
	env.L2.SendTx(tx)
	env.L2.EnsureTxSucceeded(tx)

	reads := env.L2.CallContract(ethereum.CallMsg{To: &multicall, Data: args}, nil)
	for i, key := range keys {
		env.Equal(values[i], common.BytesToHash(reads[i*32:(i+1)*32]), "read %d", i)
		requireStorageAt(env, storage, key, stored[i])
		requireStorageAt(env, multicall, key, common.Hash{})
	}
}

func testRunProgramSdkStorage(env *systest.Env) {
	rust := env.L2.DeployWasm("Owner", systest.RustProgram("sdk-storage"))
	auth := env.L2.TransactOpts("Owner")
	solidity, tx, mock, err := localgen.DeploySdkStorage(&auth, env.L2.Client)
	ensure(env, tx, err)

	// mirror sends the Solidity call's calldata to the Rust program, whose storage layout
	// has to match.
	mirror := func(tx *types.Transaction, err error) {
		ensure(env, tx, err)
		rustTx := env.L2.Info.PrepareTxTo("Owner", &rust, 1e9, nil, tx.Data())
		env.L2.SendTx(rustTx)
		env.L2.EnsureTxSucceeded(rustTx)
		statedb, err := env.L2.ExecNode.Backend.BlockChain().State()
		env.Require(err)
		env.Equal(statedb.GetStorageRoot(solidity), statedb.GetStorageRoot(rust), "storage roots")
	}
	mirror(mock.Populate(&auth))
	mirror(mock.Remove(&auth))
}

func testRunProgramLogs(env *systest.Env) {
	logger := env.L2.DeployWasm("Owner", systest.RustProgram("log"))
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))

	type traceLog struct {
		Topics []common.Hash `json:"topics"`
		Data   hexutil.Bytes `json:"data"`
	}
	traceLogs := func(tx *types.Transaction) []traceLog {
		var trace struct {
			Logs []traceLog `json:"logs"`
		}
		config := map[string]any{"tracer": "callTracer", "tracerConfig": map[string]any{"withLog": true}}
		env.Require(env.L2.Client.Client().CallContext(env.Ctx, &trace, "debug_traceTransaction", tx.Hash(), config))
		return trace.Logs
	}
	encode := func(topics []common.Hash, data []byte) []byte {
		args := []byte{byte(len(topics))}
		for _, topic := range topics {
			args = append(args, topic[:]...)
		}
		return append(args, data...)
	}
	requireLog := func(wantTopics, gotTopics []common.Hash, want, got []byte) {
		env.True(slices.Equal(wantTopics, gotTopics), "topics %v, want %v", gotTopics, wantTopics)
		env.Equal(want, got, "log data")
	}

	for count := range 5 {
		topics := make([]common.Hash, count)
		for i := range topics {
			topics[i] = testhelpers.RandomHash()
		}
		data := testhelpers.RandomSlice(testhelpers.RandomUint64(0, 48))
		tx := env.L2.Info.PrepareTxTo("Owner", &logger, 1e9, nil, encode(topics, data))
		env.L2.SendTx(tx)
		receipt := env.L2.EnsureTxSucceeded(tx)
		env.Len(receipt.Logs, 1, "logs with %d topics", count)
		requireLog(topics, receipt.Logs[0].Topics, data, receipt.Logs[0].Data)
		logs := traceLogs(tx)
		env.Len(logs, 1, "traced logs with %d topics", count)
		requireLog(topics, logs[0].Topics, data, logs[0].Data)
	}

	tx := env.L2.Info.PrepareTxTo("Owner", &logger, 1e9, nil, encode(make([]common.Hash, 5), nil))
	env.L2.SendTx(tx)
	env.L2.EnsureTxFailed(tx)

	tx = env.L2.Info.PrepareTxTo("Owner", &multicall, 1e9, nil, argsForMulticall(vm.DELEGATECALL, logger, nil, []byte{0x00}))
	env.L2.SendTx(tx)
	env.Equal(multicall, env.L2.EnsureTxSucceeded(tx).Logs[0].Address, "delegated log's address")
}

func testRunProgramMemory(env *systest.Env) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	setGasLimits := func(limit uint64) {
		tx, err := arbOwner.SetMaxBlockGasLimit(&auth, limit)
		ensure(env, tx, err)
		tx, err = arbOwner.SetMaxTxGasLimit(&auth, limit)
		ensure(env, tx, err)
	}
	setInkPrice(env, 1e4)
	setGasLimits(34_000_000)

	memory := env.L2.DeployWasm("Owner", systest.WatProgram("memory"))
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	growCall := env.L2.DeployWasm("Owner", systest.WatProgram("grow/grow-and-call"))
	growFixed := env.L2.DeployWasm("Owner", systest.WatProgram("grow/fixed"))
	memWrite := env.L2.DeployWasm("Owner", systest.WatProgram("grow/mem-write"))
	send := func(to common.Address, value *big.Int, data []byte) *types.Receipt {
		tx := env.L2.Info.PrepareTxTo("Owner", &to, 1e9, value, data)
		env.L2.SendTx(tx)
		return env.L2.EnsureTxSucceeded(tx)
	}
	// requireFailure asserts that an eth_call fails, then sends the call on-chain so the
	// validator replays the failure.
	requireFailure := func(to common.Address, data []byte, value *big.Int) {
		_, err := env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &to, Data: data, Gas: 32_000_000}, nil)
		env.True(err != nil, "call to %v should have failed", to)
		tx := env.L2.Info.PrepareTxTo("Owner", &to, 1e9, value, data)
		env.L2.SendTx(tx)
		env.L2.EnsureTxFailed(tx)
	}
	model := programs.NewMemoryModel(programs.InitialFreePages, programs.InitialPageGas)

	// The two calls expand memory to 128 pages, retract, and expand to 128 again, because
	// multicall opens one page to start and one more at runtime.
	args := argsForMulticall(vm.CALL, memory, nil, []byte{127, 50})
	args = multicallAppend(args, vm.CALL, memory, []byte{126, 80})
	gasCost := send(multicall, nil, args).GasUsedForL2()
	memCost := model.GasCost(128, 0, 0) + model.GasCost(126, 2, 128)
	logical := uint64(32_000_000 + 126*programs.InitialPageGas)
	env.True(arbmath.WithinRange(gasCost, memCost, memCost+2e5) && arbmath.WithinRange(gasCost, logical, logical+2e5),
		"gas used %d, memory model %d, logical %d", gasCost, memCost, logical)

	setGasLimits(32_000_000)
	requireFailure(multicall, args, oneEth)

	growHuge := env.L2.DeployUnactivatedWasm("Owner", systest.WatProgram("grow/grow-120"))
	activate, _ := util.NewCallParser(precompilesgen.ArbWasmABI, "activateProgram")
	activation, err := activate(growHuge)
	env.Require(err)
	// Activating grow-120 fails when grow-and-call has 64 pages open, and succeeds with its initial 4.
	args = arbmath.ConcatByteSlices([]byte{60}, types.ArbWasmAddress[:], activation)
	requireFailure(growCall, args, oneEth)
	args[0] = 0
	activationGas := send(growCall, oneEth, args).GasUsedForL2()
	env.True(activationGas >= 1659168, "activation used only %d gas", activationGas)

	// Growing grow-and-call by 120 pages reverts the call where 119 pages succeed.
	args = arbmath.ConcatByteSlices([]byte{120}, growCall[:], []byte{0}, common.Address{}.Bytes())
	requireFailure(growCall, args, oneEth)
	args = arbmath.ConcatByteSlices([]byte{119}, growCall[:], []byte{0}, common.Address{}.Bytes())
	gasCost = send(growCall, nil, args).GasUsedForL2()
	memCost = model.GasCost(127, 0, 0)
	env.True(arbmath.WithinRange(gasCost, memCost, memCost+1e5), "gas used %d, memory model %d", gasCost, memCost)

	footprint, err := arbWasm.ProgramMemoryFootprint(nil, growHuge)
	env.Require(err)
	env.Equal(uint16(120), footprint, "grow-120's memory footprint")

	// grow/fixed never calls pay_for_memory_grow.
	send(growFixed, nil, args)

	for _, tc := range []struct {
		pass       bool
		size       uint8
		spot, data uint32
	}{
		{true, 0, 0, 0},
		{true, 1, 4, 0},
		{true, 1, 65536, 0},
		{false, 1, 65536, 1}, // 1st byte out of bounds
		{false, 1, 65537, 0}, // 2nd byte out of bounds
		{true, 1, 65535, 1},  // last byte in bounds
		{false, 1, 65535, 2}, // 1st byte over-run
		{true, 2, 131072, 0},
		{false, 2, 131073, 0},
	} {
		var args []byte
		if tc.size > 0 {
			args = append(args, tc.size)
			args = binary.LittleEndian.AppendUint32(args, tc.spot)
			args = binary.LittleEndian.AppendUint32(args, tc.data)
		}
		if tc.pass {
			send(memWrite, nil, args)
		} else {
			requireFailure(memWrite, args, nil)
		}
	}
}

func testRunProgramMemoryGrowMachineLimit(env *systest.Env) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	tx, err := arbOwner.SetWasmPageLimit(&auth, 10)
	ensure(env, tx, err)

	// A grow reverts when memory.grow returns -1 at the machine's 65534-page ceiling.
	const grows, runsOut, reverts = "", "out of gas", "execution reverted"
	type growCase struct {
		pages  uint32
		reason string
	}
	runCases := func(program common.Address, cases []growCase) {
		for _, tc := range cases {
			requireCall(env, program, binary.LittleEndian.AppendUint32(nil, tc.pages), tc.reason)
		}
	}

	// Stylus v2 ignores the page limit. pay_for_memory_grow truncates the page count to a
	// u16, so growing past the machine ceiling charges little and reverts.
	runCases(env.L2.DeployWasm("Owner", systest.WatProgram("memory-grow")), []growCase{
		{8, grows}, {9, grows}, {10, grows}, {50, grows},
		{1 << 16, reverts}, {1<<16 + 8, reverts}, {1<<16 + 9, reverts}, {1<<16 + 10, reverts}, {1<<16 + 50, reverts},
	})

	// Stylus v3 enforces the limit on the initial page plus the grown ones, and charges the
	// full u32 page count.
	upgradeArbOS(env, params.ArbosVersion_59)
	runCases(env.L2.DeployWasm("Owner", systest.WatProgram("memory-grow")), []growCase{
		{8, grows}, {9, grows}, {10, runsOut}, {127, runsOut},
		{1 << 16, runsOut}, {1<<16 + 8, runsOut}, {1<<16 + 9, runsOut}, {1<<16 + 10, runsOut}, {1<<16 + 127, runsOut},
	})
}

func testRunProgramMemoryGrowOverflowCompatibility(env *systest.Env) {
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, env.L2.Client)
	env.Require(err)
	requireStylusVersion := func(want uint16) {
		got, err := arbWasm.StylusVersion(nil)
		env.Require(err)
		env.Equal(want, got, "Stylus version")
	}
	call := func(program common.Address, pages uint32) error {
		data := binary.LittleEndian.AppendUint32(nil, pages)
		_, err := env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &program, Gas: 1e9, Data: data}, nil)
		return err
	}

	// Stylus v2's pay_for_memory_grow truncates the page count to a u16, so 65536 pages
	// charge nothing and succeed.
	requireStylusVersion(2)
	v2 := env.L2.DeployWasm("Owner", systest.WatProgram("pay-for-memory-grow"))
	for pages := uint32(0); pages <= 1<<16; pages++ {
		err := call(v2, pages)
		if pages <= 127 || pages == 1<<16 {
			env.Require(err, "grow %d pages", pages)
		} else {
			env.True(err != nil, "grow %d pages should have failed", pages)
		}
	}
	requireCall(env, v2, binary.LittleEndian.AppendUint32(nil, 1<<16), "")
	requireCall(env, v2, binary.LittleEndian.AppendUint32(nil, 1<<16+1), "")

	upgradeArbOS(env, params.ArbosVersion_59)
	requireStylusVersion(3)
	v3 := env.L2.DeployWasm("Owner", systest.WatProgram("pay-for-memory-grow"))
	env.True(call(v3, 1<<16) != nil, "Stylus v3 should charge for 65536 pages")
	env.True(call(v3, 1<<16+1) != nil, "Stylus v3 should charge for 65537 pages")
}

// testRunProgramMemoryFillOverflow runs before Stylus v3, whose memory.fill masks the
// value instead of trapping on one wider than 8 bits.
func testRunProgramMemoryFillOverflow(env *systest.Env) {
	overflow := env.L2.DeployWasm("Owner", systest.WatProgram("memory-fill-overflow"))
	tx := env.L2.Info.PrepareTxTo("Owner", &overflow, 1e9, nil, nil)
	env.ErrorContains(env.L2.Client.SendTransaction(env.Ctx, tx), state.ErrSeqFilter.Error())
}

func testRunProgramEvmData(env *systest.Env) {
	// The ink-to-gas check rounds differently at each ink price.
	setInkPrice(env, testhelpers.RandomUint32(1, 20000))
	evmData := env.L2.DeployWasm("Owner", systest.RustProgram("evm-data"))
	_, mock := deployProgramTest(env)
	burnArbGas, _ := util.NewCallParser(precompilesgen.ArbosTestABI, "burnArbGas")
	burn, err := burnArbGas(big.NewInt(1_000_000))
	env.Require(err)

	funded := env.L2.Info.GetAddress("Owner")
	ecrecover := common.BytesToAddress([]byte{1})
	args := slices.Concat(funded[:], ecrecover[:], types.ArbosTestAddress[:], evmData[:], burn)
	gas := uint64(1_000_000_000)
	result, err := mock.StaticcallEvmData(&bind.CallOpts{From: testhelpers.RandomAddress()}, evmData, funded, gas, args)
	env.Require(err)
	env.True(len(result) >= 36, "evm-data returned %d bytes", len(result))
	inkPrice := uint64(binary.BigEndian.Uint32(result[0:4]))
	gasUsed := binary.BigEndian.Uint64(result[4:12]) - binary.BigEndian.Uint64(result[20:28])
	inkUsed := binary.BigEndian.Uint64(result[12:20]) - binary.BigEndian.Uint64(result[28:36])
	env.True(arbmath.Within(gasUsed, inkUsed/inkPrice, 1), "gas used %d, ink used %d at ink price %d", gasUsed, inkUsed, inkPrice)

	tx := env.L2.Info.PrepareTxTo("Owner", &evmData, gas, nil, args)
	env.L2.SendTx(tx)
	env.L2.EnsureTxSucceeded(tx)

	js := `{
		"hostio": function(info) { this.names.push(info.name); },
		"result": function() { return this.names; },
		"fault":  function() { return this.names; },
		names: []
	}`
	var trace json.RawMessage
	env.Require(env.L2.Client.Client().CallContext(env.Ctx, &trace, "debug_traceTransaction", tx.Hash(), &tracers.TraceConfig{Tracer: &js}))
	for _, hostio := range []string{"user_entrypoint", "read_args", "write_result", "user_returned"} {
		env.True(strings.Contains(string(trace), hostio), "trace is missing hostio %s: %s", hostio, trace)
	}
}

func requireStorageAt(env *systest.Env, contract common.Address, key, want common.Hash) {
	got, err := env.L2.Client.StorageAt(env.Ctx, contract, key, nil)
	env.Require(err)
	env.Equal(want, common.BytesToHash(got), "slot %v of %v", key, contract)
}
