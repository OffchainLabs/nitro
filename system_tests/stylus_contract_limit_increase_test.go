// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	_ "github.com/ethereum/go-ethereum/eth/tracers/js"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbcompress"
	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/util/colors"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

// Shared Helpers

// deployAndActivateFragmentedContract handles the common flow of reading rust files,
// splitting them, deploying fragments, constructing the root, and activating it.
func deployAndActivateFragmentedContract(
	t *testing.T,
	ctx context.Context,
	auth bind.TransactOpts,
	l2client *ethclient.Client,
	expectActivation bool,
) (common.Address, *types.Receipt) {
	file := rustFile("storage")
	name := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))

	// Read and fragment
	fragments, sourceWasm, dictType := readFragmentedContractFile(t, file, 2)
	require.Len(t, fragments, 2)

	// Deploy fragments
	auth.GasLimit = 32000000 // skip gas estimation
	addresses := make([]common.Address, 0, len(fragments))
	for i, fragment := range fragments {
		fragmentAddress := deployContract(t, ctx, auth, l2client, fragment)
		colors.PrintGrey(name, ": fragment contract", i, " deployed to ", fragmentAddress.Hex())
		addresses = append(addresses, fragmentAddress)
	}

	// Deploy root contract
	// #nosec G115
	rootContract := constructRootContract(t, uint32(len(sourceWasm)), addresses, dictType)
	rootAddress := deployContract(t, ctx, auth, l2client, rootContract)
	colors.PrintGrey(name, ": root contract deployed to ", rootAddress.Hex())

	// Activate
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
	Require(t, err)
	auth.Value = oneEth
	tx, err := arbWasm.ActivateProgram(&auth, rootAddress)
	Require(t, err)

	receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
	if expectActivation {
		Require(t, err)
		return rootAddress, receipt
	}

	require.Error(t, err)
	return rootAddress, nil
}

// Generic Runners for Limit Decrease Scenarios
// These generic functions handle the heavy lifting for Rebuild, Execute, Cache, and Deploy tests.
// They accept a `setLimitFunc` to toggle between testing MaxWasmSize and MaxFragmentCount.

type limitSetter func(t *testing.T, ctx context.Context, auth *bind.TransactOpts, client *ethclient.Client)

func runRebuildWasmStoreTest(t *testing.T, setLimit limitSetter, builderOpts ...func(*NodeBuilder)) {
	databaseEngine := rawdb.DBLeveldb
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithExtraArchs(allWasmTargets)
		b.WithArbOSVersion(params.ArbosVersion_StylusContractLimit)
		b.WithDatabase(databaseEngine)
	})
	builder, auth, cleanup := setupProgramTest(t, true, builderOpts...)
	ctx := builder.ctx
	defer cleanup()

	rootAddress, _ := deployAndActivateFragmentedContract(t, ctx, auth, builder.L2.Client, true)

	// Store value
	zero := common.Hash{}
	val := common.HexToHash("0x121233445566")
	storeTx := builder.L2Info.PrepareTxTo("Owner", &rootAddress, builder.L2Info.TransferGas, nil, argsForStorageWrite(zero, val))
	Require(t, builder.L2.Client.SendTransaction(ctx, storeTx))
	_, err := EnsureTxSucceeded(ctx, builder.L2.Client, storeTx)
	Require(t, err)

	// Decrease Limit
	auth.GasLimit = 0
	auth.Value = nil
	setLimit(t, ctx, &auth, builder.L2.Client)

	// Build 2nd Node
	testDir := t.TempDir()
	nodeBStack := testhelpers.CreateStackConfigForTest(testDir)
	nodeBStack.DBEngine = databaseEngine
	nodeB, cleanupB := builder.Build2ndNode(t, &SecondNodeParams{stackConfig: nodeBStack})

	// Ensure tx succeeds on nodeB
	_, err = EnsureTxSucceeded(ctx, nodeB.Client, storeTx)
	Require(t, err)

	// Verify read
	loadTx := builder.L2Info.PrepareTxTo("Owner", &rootAddress, builder.L2Info.TransferGas, nil, argsForStorageRead(zero))
	result, err := arbutil.SendTxAsCall(ctx, nodeB.Client, loadTx, builder.L2Info.GetAddress("Owner"), nil, true)
	Require(t, err)
	require.Equal(t, val, common.BytesToHash(result))

	// Verify Wasm Store
	wasmDb := nodeB.ExecNode.Backend.ArbInterface().BlockChain().WasmStore()
	checkWasmStoreContent(t, wasmDb, builder.execConfig.StylusTarget.WasmTargets(), 1)

	// Rebuild Test: Close, Delete Wasm, Reopen, Rebuild
	cleanupB()
	wasmPath := filepath.Join(testDir, nodeBStack.Name, "wasm")
	dirContents, err := os.ReadDir(wasmPath)
	Require(t, err)
	require.NotEmpty(t, dirContents)
	os.RemoveAll(wasmPath)

	nodeB, cleanupB = builder.Build2ndNode(t, &SecondNodeParams{stackConfig: nodeBStack})

	// Verify empty before rebuild
	wasmDbAfterDelete := nodeB.ExecNode.Backend.ArbInterface().BlockChain().WasmStore()
	storeMapAfterDelete, err := createMapFromDb(wasmDbAfterDelete)
	Require(t, err)
	require.Empty(t, storeMapAfterDelete)

	log.Info("starting rebuilding of wasm store")
	execConfig := builder.execConfig
	bc := nodeB.ExecNode.Backend.ArbInterface().BlockChain()
	Require(t, gethexec.RebuildWasmStore(ctx, wasmDbAfterDelete, nodeB.ExecNode.ExecutionDB, execConfig.RPC.MaxRecreateStateDepth, &execConfig.StylusTarget, bc, common.Hash{}, bc.CurrentBlock().Hash()))

	wasmDbAfterRebuild := nodeB.ExecNode.Backend.ArbInterface().BlockChain().WasmStore()
	checkWasmStoreContent(t, wasmDbAfterRebuild, builder.execConfig.StylusTarget.WasmTargets(), 1)
	cleanupB()
}

func runExecuteWasmTest(t *testing.T, setLimit limitSetter, deleteWasm bool, builderOpts ...func(*NodeBuilder)) {
	databaseEngine := rawdb.DBLeveldb
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithExtraArchs(allWasmTargets)
		b.WithArbOSVersion(params.ArbosVersion_StylusContractLimit)
		b.WithDatabase(databaseEngine)
	})
	builder, auth, cleanup := setupProgramTest(t, true, builderOpts...)
	ctx := builder.ctx
	defer cleanup()

	rootAddress, receipt := deployAndActivateFragmentedContract(t, ctx, auth, builder.L2.Client, true)

	// Decrease Limit
	auth.GasLimit = 0
	auth.Value = nil
	setLimit(t, ctx, &auth, builder.L2.Client)

	if deleteWasm {
		arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, builder.L2.Client)
		Require(t, err)
		l, err := arbWasm.ParseProgramActivated(*receipt.Logs[0])
		Require(t, err)

		wasmStore := builder.L2.ExecNode.Backend.ArbInterface().BlockChain().WasmStore()
		Require(t, deleteAnyKeysContainingModuleHash(wasmStore, l.ModuleHash))
	}

	// Execute Wasm
	zero := common.Hash{}
	val := common.HexToHash("0x121233445566")
	storeTx := builder.L2Info.PrepareTxTo("Owner", &rootAddress, builder.L2Info.TransferGas, nil, argsForStorageWrite(zero, val))
	Require(t, builder.L2.Client.SendTransaction(ctx, storeTx))
	_, err := EnsureTxSucceeded(ctx, builder.L2.Client, storeTx)
	Require(t, err)
}

func runCacheProgramTest(t *testing.T, setLimit limitSetter, builderOpts ...func(*NodeBuilder)) {
	databaseEngine := rawdb.DBLeveldb
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithExtraArchs(allWasmTargets)
		b.WithArbOSVersion(params.ArbosVersion_StylusContractLimit)
		b.WithDatabase(databaseEngine)
	})
	builder, auth, cleanup := setupProgramTest(t, true, builderOpts...)
	ctx := builder.ctx
	defer cleanup()

	rootAddress, receipt := deployAndActivateFragmentedContract(t, ctx, auth, builder.L2.Client, true)

	// Decrease Limit
	auth.GasLimit = 0
	auth.Value = nil
	setLimit(t, ctx, &auth, builder.L2.Client)

	// Identify module hash and delete from store
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, builder.L2.Client)
	Require(t, err)
	l, err := arbWasm.ParseProgramActivated(*receipt.Logs[0])
	Require(t, err)
	wasmStore := builder.L2.ExecNode.Backend.ArbInterface().BlockChain().WasmStore()
	Require(t, deleteAnyKeysContainingModuleHash(wasmStore, l.ModuleHash))

	// Cache
	arbWasmCache, err := precompilesgen.NewArbWasmCache(types.ArbWasmCacheAddress, builder.L2.Client)
	Require(t, err)
	_, err = arbWasmCache.CacheProgram(&auth, rootAddress)
	Require(t, err)
}

func runDeployAfterLimitTest(t *testing.T, setLimit limitSetter, builderOpts ...func(*NodeBuilder)) {
	databaseEngine := rawdb.DBLeveldb
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithExtraArchs(allWasmTargets)
		b.WithArbOSVersion(params.ArbosVersion_StylusContractLimit)
		b.WithDatabase(databaseEngine)
	})
	builder, auth, cleanup := setupProgramTest(t, true, builderOpts...)
	ctx := builder.ctx
	defer cleanup()

	// Initial Deploy
	rootAddress, _ := deployAndActivateFragmentedContract(t, ctx, auth, builder.L2.Client, true)

	// Write
	zero := common.Hash{}
	val := common.HexToHash("0x121233445566")
	storeTx := builder.L2Info.PrepareTxTo("Owner", &rootAddress, builder.L2Info.TransferGas, nil, argsForStorageWrite(zero, val))
	Require(t, builder.L2.Client.SendTransaction(ctx, storeTx))
	_, err := EnsureTxSucceeded(ctx, builder.L2.Client, storeTx)
	Require(t, err)

	// Decrease Limit
	auth.GasLimit = 0
	auth.Value = nil
	setLimit(t, ctx, &auth, builder.L2.Client)

	// Second Deploy (should fail)
	deployAndActivateFragmentedContract(t, ctx, auth, builder.L2.Client, false)
}

// Specific Implementations of Limit Tests

// Shared Limit Setters
func setWasmLimitTo10k(t *testing.T, ctx context.Context, auth *bind.TransactOpts, client *ethclient.Client) {
	setWasmLimit(t, ctx, auth, client, 10000)
}

func setWasmLimitTo7k(t *testing.T, ctx context.Context, auth *bind.TransactOpts, client *ethclient.Client) {
	setWasmLimit(t, ctx, auth, client, 7000)
}

func setWasmLimit(t *testing.T, ctx context.Context, auth *bind.TransactOpts, client *ethclient.Client, size uint32) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, client)
	Require(t, err)
	tx, err := arbOwner.SetWasmMaxSize(auth, size)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, client, tx)
	Require(t, err)
}

func setFragmentLimitTo1(t *testing.T, ctx context.Context, auth *bind.TransactOpts, client *ethclient.Client) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, client)
	Require(t, err)
	tx, err := arbOwner.SetMaxStylusContractFragments(auth, 1)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, client, tx)
	Require(t, err)
}

// Tests: Decrease Max Wasm Size
func TestRebuildWasmStoreWithDecreasedMaxWasmSize(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		runRebuildWasmStoreTest(t, setWasmLimitTo10k, recorderOpt)
	})
}
func TestExecuteWasmWithDecreasedMaxWasmSizeWasmPresent(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		runExecuteWasmTest(t, setWasmLimitTo10k, false, recorderOpt)
	})
}
func TestExecuteWasmWithDecreasedMaxWasmSizeRecoverWasm(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		runExecuteWasmTest(t, setWasmLimitTo10k, true, recorderOpt)
	})
}
func TestCacheProgramWithDecreasedMaxWasmSizeRecoverWasm(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		runCacheProgramTest(t, setWasmLimitTo10k, recorderOpt)
	})
}
func TestDeployingContractBeforeAndAfterDecreaseMaxWasmSize(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		runDeployAfterLimitTest(t, setWasmLimitTo7k, recorderOpt)
	})
}

// Tests: Decrease Max Fragment Count
func TestRebuildWasmStoreWithDecreasedMaxFragmentCount(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		runRebuildWasmStoreTest(t, setFragmentLimitTo1, recorderOpt)
	})
}
func TestExecuteWasmWithDecreasedMaxFragmentCountWasmPresent(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		runExecuteWasmTest(t, setFragmentLimitTo1, false, recorderOpt)
	})
}
func TestExecuteWasmWithDecreasedMaxFragmentCountRecoverWasm(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		runExecuteWasmTest(t, setFragmentLimitTo1, true, recorderOpt)
	})
}
func TestCacheProgramWithDecreasedMaxFragmentCountRecoverWasm(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		runCacheProgramTest(t, setFragmentLimitTo1, recorderOpt)
	})
}
func TestDeployingContractBeforeAndAfterDecreaseMaxFragmentCount(t *testing.T) {
	testProgramDefaultRecorderOnly(t, func(t *testing.T, recorderOpt func(*NodeBuilder)) {
		runDeployAfterLimitTest(t, setFragmentLimitTo1, recorderOpt)
	})
}

// readFragmentedContractFile reads, compiles, compresses, and fragments a contract.
func readFragmentedContractFile(t *testing.T, file string, fragmentCount uint16) ([][]byte, []byte, arbcompress.Dictionary) {
	t.Helper()
	name := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	source, err := os.ReadFile(file)
	Require(t, err)

	// #nosec G115
	randDict := arbcompress.Dictionary((len(file) + len(t.Name())) % 2)

	wasmSource, err := programs.Wat2Wasm(source)
	Require(t, err)

	fragments := make([][]byte, 0, fragmentCount)

	compressedWasm, err := arbcompress.Compress(wasmSource, arbcompress.LEVEL_WELL, randDict)
	Require(t, err)

	toKb := func(data []byte) float64 { return float64(len(data)) / 1024.0 }
	colors.PrintGrey(fmt.Sprintf("%v: len %.2fK vs %.2fK", name, toKb(compressedWasm), toKb(wasmSource)))

	prefix := state.NewStylusFragmentPrefix()
	payloadLen := len(compressedWasm)
	chunkSize := (payloadLen + int(fragmentCount) - 1) / int(fragmentCount)

	for i := 0; i < int(fragmentCount); i++ {
		start := i * chunkSize
		if start >= payloadLen {
			break
		}
		end := start + chunkSize
		if end > payloadLen {
			end = payloadLen
		}
		frag := make([]byte, 0, len(prefix)+(end-start))
		frag = append(frag, prefix...)
		frag = append(frag, compressedWasm[start:end]...)
		fragments = append(fragments, frag)
	}

	return fragments, wasmSource, randDict
}

func constructRootContract(
	t *testing.T,
	dictionaryTypeUncompressedWasmSize uint32,
	addresses []common.Address,
	dictionaryType arbcompress.Dictionary,
) []byte {
	t.Helper()
	// prefix 3 bytes + dict 1 byte + length 4 bytes + len(address) * 20 bytes
	contract := make([]byte, 0, 3+1+4+len(addresses)*common.AddressLength)
	contract = append(contract, state.NewStylusRootPrefix(byte(dictionaryType))...)
	var sizeBuf [4]byte
	binary.BigEndian.PutUint32(sizeBuf[:], dictionaryTypeUncompressedWasmSize)
	contract = append(contract, sizeBuf[:]...)
	for _, addr := range addresses {
		contract = append(contract, addr.Bytes()...)
	}
	return contract
}

func deleteAnyKeysContainingModuleHash(db ethdb.KeyValueStore, moduleHash common.Hash) error {
	it := db.NewIterator(nil, nil)
	defer it.Release()

	batch := db.NewBatch()
	mh := moduleHash.Bytes()

	for it.Next() {
		k := it.Key()
		if bytes.Contains(k, mh) {
			kk := append([]byte(nil), k...)
			err := batch.Delete(kk)
			if err != nil {
				return err
			}
		}
	}
	if err := it.Error(); err != nil {
		return err
	}
	return batch.Write()
}
