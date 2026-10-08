// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	_ "github.com/ethereum/go-ethereum/eth/tracers/js"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/arbcompress"
	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/execution/gethexec"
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

func TestProgramInfiniteLoopShouldCauseErrOutOfGas(t *testing.T) {
	testProgramRecorderModes(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		testInfiniteLoopCausesErrOutOfGas(t, false, recorderOpt)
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
