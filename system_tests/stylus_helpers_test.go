// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//go:build stylustest && !race

package arbtest

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/colors"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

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

func testEvmData(t *testing.T, jit bool, builderOpts ...func(*NodeBuilder)) {
	builder, auth, cleanup := setupProgramTest(t, jit, builderOpts...)
	builder.WithPrestateTracerChecks = true
	ctx := builder.ctx
	l2info := builder.L2Info
	l2client := builder.L2.Client
	defer cleanup()
	evmDataAddr := deployWasm(t, ctx, auth, l2client, rustFile("evm-data"))

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		return receipt
	}
	burnArbGas, _ := util.NewCallParser(precompilesgen.ArbosTestABI, "burnArbGas")

	_, tx, mock, err := localgen.DeployProgramTest(&auth, l2client)
	ensure(tx, err)

	evmDataGas := uint64(1000000000)
	gasToBurn := uint64(1000000)
	callBurnData, err := burnArbGas(new(big.Int).SetUint64(gasToBurn))
	Require(t, err)
	fundedAddr := l2info.Accounts["Faucet"].Address
	ethPrecompile := common.BigToAddress(big.NewInt(1))
	arbTestAddress := types.ArbosTestAddress

	evmDataData := []byte{}
	evmDataData = append(evmDataData, fundedAddr.Bytes()...)
	evmDataData = append(evmDataData, ethPrecompile.Bytes()...)
	evmDataData = append(evmDataData, arbTestAddress.Bytes()...)
	evmDataData = append(evmDataData, evmDataAddr.Bytes()...)
	evmDataData = append(evmDataData, callBurnData...)
	opts := bind.CallOpts{
		From: testhelpers.RandomAddress(),
	}

	result, err := mock.StaticcallEvmData(&opts, evmDataAddr, fundedAddr, evmDataGas, evmDataData)
	Require(t, err)

	advance := func(count int, name string) []byte {
		t.Helper()
		if len(result) < count {
			Fatal(t, "not enough data left", name, count, len(result))
		}
		data := result[:count]
		result = result[count:]
		return data
	}
	getU32 := func(name string) uint32 {
		t.Helper()
		return binary.BigEndian.Uint32(advance(4, name))
	}
	getU64 := func(name string) uint64 {
		t.Helper()
		return binary.BigEndian.Uint64(advance(8, name))
	}

	inkPrice := uint64(getU32("ink price"))
	gasLeftBefore := getU64("gas left before")
	inkLeftBefore := getU64("ink left before")
	gasLeftAfter := getU64("gas left after")
	inkLeftAfter := getU64("ink left after")

	gasUsed := gasLeftBefore - gasLeftAfter
	calculatedGasUsed := (inkLeftBefore - inkLeftAfter) / inkPrice

	// Should be within 1 gas
	if !arbmath.Within(gasUsed, calculatedGasUsed, 1) {
		Fatal(t, "gas and ink converted to gas don't match", gasUsed, calculatedGasUsed, inkPrice)
	}

	tx = l2info.PrepareTxTo("Owner", &evmDataAddr, evmDataGas, nil, evmDataData)
	ensure(tx, l2client.SendTransaction(ctx, tx))

	// test hostio tracing
	js := `{
            "hostio": function(info) { this.names.push(info.name); },
            "result": function() { return this.names; },
            "fault":  function() { return this.names; },
            names: []
        }`
	var trace json.RawMessage
	traceConfig := &tracers.TraceConfig{
		Tracer: &js,
	}
	rpc := l2client.Client()
	err = rpc.CallContext(ctx, &trace, "debug_traceTransaction", tx.Hash(), traceConfig)
	Require(t, err)

	for _, item := range []string{"user_entrypoint", "read_args", "write_result", "user_returned"} {
		if !strings.Contains(string(trace), item) {
			Fatal(t, "tracer missing hostio ", item, " ", trace)
		}
	}
	colors.PrintGrey("trace: ", string(trace))

	validateBlocks(t, 1, jit, builder)
}
