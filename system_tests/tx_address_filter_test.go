// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/arbitrum/filter"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/util"
	filteringreportapi "github.com/offchainlabs/nitro/cmd/filtering-report/api"
	"github.com/offchainlabs/nitro/cmd/filtering-report/signer/signertest"
	"github.com/offchainlabs/nitro/cmd/genericconf"
	"github.com/offchainlabs/nitro/execution"
	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/util/s3client"
	"github.com/offchainlabs/nitro/util/s3syncer"
	"github.com/offchainlabs/nitro/util/sqsclient"
)

func storeFilterHashes(t *testing.T, store *addressfilter.HashStore, id uuid.UUID, salt uuid.UUID, scheme addressfilter.HashingScheme, hashes []common.Hash, digest string) {
	t.Helper()
	require.NoError(t, store.Store(digest, len(hashes), func(addHash func(common.Hash)) (*addressfilter.ListMeta, error) {
		for _, h := range hashes {
			addHash(h)
		}
		return &addressfilter.ListMeta{ID: id, Salt: salt, Scheme: scheme}, nil
	}))
}

func isFilteredError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "Transaction rejected by chain policy")
}

func deployAddressFilterTestContract(t *testing.T, ctx context.Context, builder *NodeBuilder) (common.Address, *localgen.AddressFilterTest) {
	t.Helper()
	auth := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	addr, tx, contract, err := localgen.DeployAddressFilterTest(&auth, builder.L2.Client)
	Require(t, err, "could not deploy AddressFilterTest contract")
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
	return addr, contract
}

// runStylusCallFilterTest deploys multicall.wasm as the Stylus caller and exercises
// the call hostio against a filtered target (contract or EOA).
func runStylusCallFilterTest(t *testing.T, useEOATarget bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false)
	builder.isSequencer = true
	filteringReportStack, endpoint := SetupFilteringReport(t)
	builder.execConfig.TransactionFiltering.FilteringReportRPCClient.URL = filteringReportStack.HTTPEndpoint()
	s3Filter := setupFakeS3AddressFilter(t, builder)
	cleanup := builder.Build(t)
	defer cleanup()

	auth := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	multicallAddr := deployWasm(t, ctx, auth, builder.L2.Client, rustFile("multicall"))

	var filteredAddr common.Address
	if useEOATarget {
		builder.L2Info.GenerateAccount("FilteredEOA")
		filteredAddr = builder.L2Info.GetAddress("FilteredEOA")
	} else {
		auth2 := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
		filteredAddr = deployWasm(t, ctx, auth2, builder.L2.Client, rustFile("storage"))
	}

	s3Filter.setFilteredAddresses(t, ctx, builder.L2.ExecNode, []common.Address{filteredAddr})

	args := argsForMulticall(vm.CALL, filteredAddr, nil, nil)
	tx := builder.L2Info.PrepareTxTo("Owner", &multicallAddr, 10_000_000, common.Big0, args)
	err := builder.L2.Client.SendTransaction(ctx, tx)
	if err == nil {
		t.Fatal("expected Stylus CALL to filtered target to be rejected")
	}
	if !isFilteredError(err) {
		t.Fatalf("expected filtered error, got: %v", err)
	}

	report := endpoint.NextReport(t)
	CheckCommonReportFields(t, ctx, builder, report, tx)
	if report.IsDelayed {
		t.Fatal("report should not be marked as delayed")
	}
	found := false
	for _, fa := range report.FilteredAddresses {
		if fa.Address == filteredAddr && fa.FilterReason.Reason == filter.ReasonCallTarget {
			if fa.FilterReason.EventRuleMatch != nil {
				t.Fatal("expected nil EventRuleMatch for Stylus call-target filter")
			}
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("report should contain filtered address %s with reason %s, got %+v", filteredAddr.Hex(), filter.ReasonCallTarget, report.FilteredAddresses)
	}
}

func TestAddressFilterStylusCallToContract(t *testing.T) {
	runStylusCallFilterTest(t, false)
}

func TestAddressFilterStylusCallToEOA(t *testing.T) {
	runStylusCallFilterTest(t, true)
}

// TestAddressFilterStylusCacheNoLeak verifies a dropped (filtered) tx doesn't
// leave its Stylus program warm for a later committed tx in the same block. If it
// did, the sequencer would charge cached init gas where replay (which never saw
// the dropped tx) charges cold.
func TestAddressFilterStylusCacheNoLeak(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The recent-wasms cache is gated to ArbOS 60.
	builder := NewNodeBuilder(ctx).DefaultConfig(t, false).WithArbOSVersion(params.ArbosVersion_60)
	builder.isSequencer = true
	s3Filter := setupFakeS3AddressFilter(t, builder)
	cleanup := builder.Build(t)
	defer cleanup()

	auth := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	multicallAddr := deployWasm(t, ctx, auth, builder.L2.Client, rustFile("multicall"))

	builder.L2Info.GenerateAccount("FilteredEOA")
	filteredAddr := builder.L2Info.GetAddress("FilteredEOA")
	s3Filter.setFilteredAddresses(t, ctx, builder.L2.ExecNode, []common.Address{filteredAddr})

	// Distinct senders so nonces don't couple the txs.
	for _, name := range []string{"SenderA", "SenderB", "SenderC"} {
		builder.L2Info.GenerateAccount(name)
		builder.L2.TransferBalance(t, "Owner", name, big.NewInt(1e18), builder.L2Info)
	}
	txA := builder.L2Info.PrepareTxTo("SenderA", &multicallAddr, 1e7, nil, argsForMulticall(vm.CALL, filteredAddr, nil, nil))
	txB := builder.L2Info.PrepareTxTo("SenderB", &multicallAddr, 1e7, nil, multicallEmptyArgs())
	txC := builder.L2Info.PrepareTxTo("SenderC", &multicallAddr, 1e7, nil, multicallEmptyArgs())

	block, txResults := sequenceTransactionsInTheSameBlock(t, builder, types.Transactions{txA, txB, txC})
	require.NotNil(t, block, "block should have been created")
	require.Len(t, txResults, 3)
	require.Error(t, txResults[0].Err, "txA should be dropped by the filter")
	require.Truef(t, isFilteredError(txResults[0].Err), "txA must fail with a filter error (not be included), got: %v", txResults[0].Err)
	require.NoError(t, txResults[1].Err, "txB should commit")
	require.NoError(t, txResults[2].Err, "txC should commit")

	rcptB, err := builder.L2.EnsureTxSucceeded(txB)
	require.NoError(t, err)
	rcptC, err := builder.L2.EnsureTxSucceeded(txC)
	require.NoError(t, err)
	require.Equal(t, rcptB.BlockNumber.Uint64(), rcptC.BlockNumber.Uint64(), "txB and txC must share a block")

	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, builder.L2.Client)
	require.NoError(t, err)
	initGas, err := arbWasm.ProgramInitGas(nil, multicallAddr)
	require.NoError(t, err)
	discount := initGas.Gas - initGas.GasWhenCached
	require.Greater(t, discount, uint64(0), "sanity: cached init must be cheaper than cold")

	// txB pays cold init and txC cached; the difference is charged to the
	// WasmComputation dimension. If txA had leaked its warm-start, txB would be
	// cached too and the dimensions would match.
	assertStylusInitGasDelta(t, rcptB, rcptC, discount)
}

// assertStylusInitGasDelta asserts that two receipts for byte-identical Stylus
// calls differ in L2 gas by exactly wantDelta, with `cold` exceeding `cached`.
// The L1 poster component is excluded because it depends on block contents.
func assertStylusInitGasDelta(t *testing.T, cold, cached *types.Receipt, wantDelta uint64) {
	t.Helper()
	coldGas := cold.GasUsed - cold.GasUsedForL1
	cachedGas := cached.GasUsed - cached.GasUsedForL1
	require.Equalf(t, wantDelta, coldGas-cachedGas,
		"L2 gas must differ by the init discount (cold=%d cached=%d)", coldGas, cachedGas)
}

// TestStylusWarmStartCacheSurvivesRevert is the complement to
// TestAddressFilterStylusCacheNoLeak: a tx that warms a Stylus program and then
// reverts but is still included must keep the warming, so a later committed call in
// the same block is charged cached, not cold. Guards against dropping warmings on
// revert
func TestStylusWarmStartCacheSurvivesRevert(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false).WithArbOSVersion(params.ArbosVersion_60)
	builder.isSequencer = true
	cleanup := builder.Build(t)
	defer cleanup()

	auth := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	multicallAddr := deployWasm(t, ctx, auth, builder.L2.Client, rustFile("multicall"))

	// multicall -> CALL ArbDebug.customRevert: the multicall program is warmed
	// (init paid) before it calls the precompile, which reverts the whole tx.
	customRevert, _ := util.NewCallParser(precompilesgen.ArbDebugABI, "customRevert")
	revertCalldata, err := customRevert(uint64(32))
	require.NoError(t, err)
	revertArgs := argsForMulticall(vm.CALL, types.ArbDebugAddress, nil, revertCalldata)

	for _, name := range []string{"Reverter", "SenderW1", "SenderW2"} {
		builder.L2Info.GenerateAccount(name)
		builder.L2.TransferBalance(t, "Owner", name, big.NewInt(1e18), builder.L2Info)
	}
	txRevert := builder.L2Info.PrepareTxTo("Reverter", &multicallAddr, 1e7, nil, revertArgs)
	txW1 := builder.L2Info.PrepareTxTo("SenderW1", &multicallAddr, 1e7, nil, multicallEmptyArgs())
	txW2 := builder.L2Info.PrepareTxTo("SenderW2", &multicallAddr, 1e7, nil, multicallEmptyArgs())

	block, txResults := sequenceTransactionsInTheSameBlock(t, builder, types.Transactions{txRevert, txW1, txW2})
	require.NotNil(t, block)
	require.Len(t, txResults, 3)
	// A reverted tx is still included (not a sequencing drop), so no error here.
	require.NoError(t, txResults[0].Err)
	require.NoError(t, txResults[1].Err)
	require.NoError(t, txResults[2].Err)

	// txRevert is included with failed status (reverted), proving it ran and warmed
	// the program rather than being dropped.
	rcptRevert, err := builder.L2.Client.TransactionReceipt(ctx, txRevert.Hash())
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusFailed, rcptRevert.Status, "txRevert should be included but reverted")

	rcptW1, err := builder.L2.EnsureTxSucceeded(txW1)
	require.NoError(t, err)
	rcptW2, err := builder.L2.EnsureTxSucceeded(txW2)
	require.NoError(t, err)
	require.Equal(t, rcptW1.BlockNumber.Uint64(), rcptW2.BlockNumber.Uint64(), "txW1 and txW2 must share a block")

	// Both committed calls are warm (txRevert kept the program warm), so they match
	// in every multi-gas dimension. If the warming were dropped on revert, txW1
	// would pay cold init and WasmComputation would differ.
	assertStylusInitGasDelta(t, rcptW1, rcptW2, 0)
}

func TestFilteringReadyWithoutAddressFilter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false)
	builder.isSequencer = true
	cleanup := builder.Build(t)
	defer cleanup()

	if !builder.L2.ExecNode.Sequencer.FilteringReady() {
		t.Fatal("FilteringReady should be true when no address filter service is configured")
	}
}

func TestSyncBlockedUntilFilteringReady(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false)
	builder.isSequencer = true
	// Use large MsgLag and SyncInterval to prevent ConsensusExecutionSyncer from overwriting it.
	builder.execConfig.SyncMonitor.MsgLag = time.Hour
	builder.nodeConfig.ConsensusExecutionSyncer.SyncInterval = time.Hour
	cleanup := builder.Build(t)
	defer cleanup()

	execNode := builder.L2.ExecNode

	// Small delay to ensure ConsensusExecutionSyncer's initial sync call
	// (which happens immediately on start) completes before we set our own data.
	time.Sleep(500 * time.Millisecond)

	// Push sync data to make SyncMonitor.Synced return true
	execNode.SyncMonitor.SetConsensusSyncData(&execution.ConsensusSyncData{
		Synced:          true,
		MaxMessageCount: 1,
		UpdatedAt:       time.Now(),
	})

	if !execNode.SyncMonitor.Synced(ctx) {
		t.Fatal("SyncMonitor.Synced should return true after pushing sync data")
	}

	// Create a filter service with valid config but without loaded rules
	filterCfg := &addressfilter.Config{
		Files: []addressfilter.FileConfig{{
			Config: s3syncer.Config{
				Config:      s3client.Config{Region: "us-east-1"},
				Bucket:      "test-bucket",
				ObjectKey:   "test-key",
				DownloadDir: t.TempDir(),
			},
			PollInterval: 5 * time.Minute,
		}},
		CacheSize:                 100,
		AddressCheckerWorkerCount: 1,
		AddressCheckerQueueSize:   10,
	}
	filterService, err := addressfilter.NewFilterService(filterCfg)
	Require(t, err)
	execNode.Sequencer.SetAddressFilterServiceForTest(t, filterService)

	// Filter service exists but rules haven't been loaded
	if execNode.Sequencer.FilteringReady() {
		t.Fatal("FilteringReady should be false before filter rules are loaded")
	}

	if execNode.Synced(ctx) {
		t.Fatal("Synced should return false when filtering is not ready")
	}

	// Store hashes to the hashstore so FilteringReady returns true
	storeFilterHashes(t, filterService.GetHashStore(t, 0), uuid.New(), testFilterSalt, addressfilter.HashingSchemeStringInput, nil, "test-digest")

	if !execNode.Sequencer.FilteringReady() {
		t.Fatal("FilteringReady should be true after filter rules are loaded")
	}

	if !execNode.Synced(ctx) {
		t.Fatal("Synced should return true when both SyncMonitor is synced and filtering is ready")
	}
}

func TestPeriodicFilterSetIDReporting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	signingPair := signertest.NewSigningPair(t)

	// Capture every POST sent to the "external provider".
	reportCh := make(chan addressfilter.FilterSetIDsReport, 16)
	externalEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
			http.Error(w, "bad method", http.StatusMethodNotAllowed)
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("expected Content-Type application/json, got %s", ct)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		if err := signingPair.Verifier.VerifyHTTPRequest(r, body); err != nil {
			t.Errorf("verifier rejected filter-set ids report: %v", err)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var report addressfilter.FilterSetIDsReport
		if err := json.Unmarshal(body, &report); err != nil {
			t.Errorf("unmarshal body: %v", err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		select {
		case reportCh <- report:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer externalEndpoint.Close()

	// Stand up the filtering-report service pointing at the external endpoint.
	filteringReportStack := filteringreportapi.NewTestStack(t, &sqsclient.MockQueueClient{}, &genericconf.HTTPClientConfig{
		URL:     externalEndpoint.URL,
		Timeout: 5 * time.Second,
	}, signingPair.Signer)

	// Build an active sequencer node wired to the filtering-report service.
	builder := NewNodeBuilder(ctx).DefaultConfig(t, false)
	builder.isSequencer = true
	builder.execConfig.TransactionFiltering.FilteringReportRPCClient.URL = filteringReportStack.HTTPEndpoint()
	builder.execConfig.Sequencer.FilterSetReportingInterval = 200 * time.Millisecond
	cleanup := builder.Build(t)
	defer cleanup()

	// Inject an enabled filter service (without S3) with two files and a
	// static list, so the report must carry every list's id, and wire it into
	// the sequencer via the test-only setter. Using a direct hash store
	// Store() lets us control the file ids deterministically.
	staticID := uuid.New()
	fileConfig := func(objectKey string) addressfilter.FileConfig {
		return addressfilter.FileConfig{
			Config: s3syncer.Config{
				Config:      s3client.Config{Region: "us-east-1"},
				Bucket:      "test-bucket",
				ObjectKey:   objectKey,
				DownloadDir: t.TempDir(),
			},
			PollInterval: 5 * time.Minute,
		}
	}
	filterCfg := &addressfilter.Config{
		Files:                     []addressfilter.FileConfig{fileConfig("test-key-0"), fileConfig("test-key-1")},
		StaticList:                `{"id":"` + staticID.String() + `","hashing_scheme":"plaintext","hashes":[]}`,
		CacheSize:                 100,
		AddressCheckerWorkerCount: 1,
		AddressCheckerQueueSize:   10,
	}
	filterService, err := addressfilter.NewFilterService(filterCfg)
	require.NoError(t, err)
	builder.L2.ExecNode.Sequencer.SetAddressFilterServiceForTest(t, filterService)

	salt, err := uuid.Parse("3ccf0cbf-b23f-47ba-9c2f-4e7bd672b4c7")
	require.NoError(t, err)

	idFile0 := uuid.New()
	idFile1 := uuid.New()
	storeFilterHashes(t, filterService.GetHashStore(t, 0), idFile0, salt, addressfilter.HashingSchemeRawBytesInput, nil, "test-digest-0")
	storeFilterHashes(t, filterService.GetHashStore(t, 1), idFile1, salt, addressfilter.HashingSchemeRawBytesInput, nil, "test-digest-1")

	expectedChainID := builder.L2.ExecNode.ExecEngine.ChainID().Uint64()
	waitForReport := func(wantIDs []uuid.UUID) addressfilter.FilterSetIDsReport {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case got := <-reportCh:
				if slices.Equal(got.FilterSetIDs, wantIDs) {
					return got
				}
				// Drop stale reports (e.g. from the previous ids during rotation).
			case <-deadline:
				t.Fatalf("timed out waiting for report with filter-set ids %s", wantIDs)
			}
		}
	}

	first := waitForReport([]uuid.UUID{idFile0, idFile1, staticID})
	require.Equal(t, expectedChainID, first.ChainID, "chain id mismatch")
	require.False(t, first.ReportedAt.IsZero(), "reported-at should be set")

	// Rotate the first file's filter set; the next reporting tick must pick
	// up its new id while the other ids are unchanged.
	idFile0Rotated := uuid.New()
	storeFilterHashes(t, filterService.GetHashStore(t, 0), idFile0Rotated, salt, addressfilter.HashingSchemeRawBytesInput, nil, "test-digest-0-rotated")

	second := waitForReport([]uuid.UUID{idFile0Rotated, idFile1, staticID})
	require.Equal(t, expectedChainID, second.ChainID, "chain id mismatch after rotation")
	require.True(t, second.ReportedAt.After(first.ReportedAt) || second.ReportedAt.Equal(first.ReportedAt),
		"second report's reported-at (%s) should be >= first (%s)", second.ReportedAt, first.ReportedAt)

	// An inactive sequencer must not report. Pause, then wait out any tick that
	// was already past the IsActive check before draining stale reports.
	builder.L2.ExecNode.Sequencer.Pause()
	time.Sleep(500 * time.Millisecond)
	for drained := false; !drained; {
		select {
		case <-reportCh:
		default:
			drained = true
		}
	}

	id3 := uuid.New()
	storeFilterHashes(t, filterService.GetHashStore(t, 0), id3, salt, addressfilter.HashingSchemeRawBytesInput, nil, "test-digest-3")

	select {
	case got := <-reportCh:
		t.Fatalf("paused sequencer sent filter-set ids report %s", got.FilterSetIDs)
	case <-time.After(1 * time.Second):
	}

	// Reporting must resume once the sequencer becomes active again.
	builder.L2.ExecNode.Sequencer.Activate()
	third := waitForReport([]uuid.UUID{id3, idFile1, staticID})
	require.Equal(t, expectedChainID, third.ChainID, "chain id mismatch after reactivation")
}

func TestGenerateAddressHashesFixtureScript(t *testing.T) {
	const script = "../scripts/generate-address-hashes-fixture.sh"
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available; skipping generator script test")
	}
	salt := uuid.MustParse("ce823987-8c5b-42c8-9d44-11df313b91e9")
	addrs := []common.Address{
		common.HexToAddress("0xddfabcdc4d8ffc6d5beaf154f18b778f892a0740"), // vendor vector
		common.HexToAddress("0x0000000000000000000000000000000000000000"), // all-zero
		common.HexToAddress("0xffffffffffffffffffffffffffffffffffffffff"), // all-ff
	}
	addrStrs := make([]string, len(addrs))
	for i, a := range addrs {
		addrStrs[i] = a.Hex()
	}
	csv := strings.Join(addrStrs, ",")

	for _, scheme := range []addressfilter.HashingScheme{
		addressfilter.HashingSchemeStringInput,
		addressfilter.HashingSchemeRawBytesInput,
		addressfilter.HashingSchemePlaintext,
	} {
		t.Run(string(scheme), func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "list.json")
			cmd := exec.Command("bash", script, // #nosec G204 -- test-only, all args are in-test constants
				"--hashing-scheme", string(scheme),
				"--salt", salt.String(),
				"--addresses", csv,
				"--size", "1MB", "--out", out)
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("generator failed: %v\n%s", err, b)
			}

			var payload struct {
				Salt          string   `json:"salt"`
				HashingScheme string   `json:"hashing_scheme"`
				Hashes        []string `json:"hashes"`
			}
			data, err := os.ReadFile(out)
			Require(t, err)
			Require(t, json.Unmarshal(data, &payload))
			if payload.HashingScheme != string(scheme) {
				t.Fatalf("hashing_scheme: got %q want %q", payload.HashingScheme, scheme)
			}

			hashes := make([]common.Hash, len(payload.Hashes))
			set := make(map[common.Hash]struct{}, len(payload.Hashes))
			for i, h := range payload.Hashes {
				hashes[i] = common.HexToHash(h)
				set[hashes[i]] = struct{}{}
			}

			// Each address's production-computed hash must appear in the generated file.
			prefix := addressfilter.GetHashStringInputPrefix(salt)
			for _, a := range addrs {
				var want common.Hash
				switch scheme {
				case addressfilter.HashingSchemeRawBytesInput:
					want = addressfilter.HashRawBytesInput(salt, a)
				case addressfilter.HashingSchemePlaintext:
					want = common.BytesToHash(a.Bytes())
				default:
					want = addressfilter.HashStringInputWithPrefix(prefix, a)
				}
				if _, ok := set[want]; !ok {
					t.Fatalf("addr %s: production hash %s missing from generated file", a.Hex(), want.Hex())
				}
			}

			// The generated file loads and filters via the production HashStore.
			store := addressfilter.NewHashStore(100)
			storeFilterHashes(t, store, uuid.New(), salt, scheme, hashes, "test")
			for _, a := range addrs {
				if restricted, _ := store.IsRestricted(a); !restricted {
					t.Fatalf("addr %s should be restricted under %s", a.Hex(), scheme)
				}
			}
			if restricted, _ := store.IsRestricted(common.HexToAddress("0x00000000000000000000000000000000cafef00d")); restricted {
				t.Fatal("unlisted address must not be restricted")
			}
		})
	}
}
