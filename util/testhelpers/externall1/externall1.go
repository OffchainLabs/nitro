// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package externall1 runs a pinned upstream geth as a test parent chain, one
// process per call, chosen from the presets in l1-forks.json.
package externall1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethclient/gethclient"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/util/testhelpers"
)

const (
	startupTimeout  = 30 * time.Second
	shutdownTimeout = 5 * time.Second
	logTailBytes    = 16 * 1024
	GasLimit        = 150_000_000
	// AmsterdamNewAccountTransferGas is what Amsterdam charges a value transfer
	// that creates its recipient: 120 state bytes at 1,530 gas each, on top of
	// the legacy 21,000.
	AmsterdamNewAccountTransferGas = params.TxGas + 120*1_530
)

// ChainID is the developer genesis chain id every preset runs with.
var ChainID = big.NewInt(1337)

// Params configures one external L1.
type Params struct {
	// GethBinary optionally selects a specific geth binary. Empty means
	// "resolve it": NITRO_TEST_L1_GETH first, then the pinned binary for Fork.
	GethBinary string
	// Fork selects the L1 fork preset the external geth runs with.
	Fork forks.Fork
	// Alloc sets these accounts' genesis balances.
	Alloc map[common.Address]*big.Int
	// BaseFee replaces the developer genesis base fee when set.
	BaseFee *big.Int
	// Coinbase receives the priority fees of every block the MiningClient seals.
	Coinbase common.Address
	// GenesisOverrides is layered on top of the fork preset's
	// forkScheduleOverrides from l1-forks.json and merged into the genesis
	// chain config. The caller wins per key; a nil value deletes the key.
	GenesisOverrides map[string]interface{}
	// HTTP also serves the eth namespace over HTTP at L1.HTTPEndpoint, for a
	// process the test starts.
	HTTP bool
}

// L1 is a started external geth.
type L1 struct {
	// Client sends through MiningClient, so every transaction it sends is mined.
	Client       *ethclient.Client
	GethClient   *gethclient.Client
	MiningClient *MiningClient
	BlobReader   *BlobReader
	// HTTPEndpoint is the HTTP RPC URL, empty unless Params.HTTP was set.
	HTTPEndpoint string
	// Close shuts down the geth process. It is idempotent and also registered
	// via t.Cleanup.
	Close func()
}

type synchronizedBuffer struct {
	mu sync.Mutex
	b  [logTailBytes]byte
	// next is the position of the next byte to overwrite. Once the buffer is
	// full, it also identifies the oldest retained byte.
	next int
	size int
}

func (b *synchronizedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	written := len(data)
	if written >= len(b.b) {
		copy(b.b[:], data[written-len(b.b):])
		b.next = 0
		b.size = len(b.b)
		return written, nil
	}
	for len(data) > 0 {
		copied := copy(b.b[b.next:], data)
		b.next = (b.next + copied) % len(b.b)
		data = data[copied:]
	}
	b.size = min(len(b.b), b.size+written)
	return written, nil
}

func (b *synchronizedBuffer) tail(limit int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	limit = min(limit, b.size)
	start := (b.next - limit + len(b.b)) % len(b.b)
	if start+limit <= len(b.b) {
		return string(b.b[start : start+limit])
	}
	data := make([]byte, limit)
	copied := copy(data, b.b[start:])
	copy(data[copied:], b.b[:limit-copied])
	return string(data)
}

// Start runs geth on a dev genesis for p.Fork and returns once it serves RPC.
func Start(t testing.TB, ctx context.Context, p Params) *L1 {
	t.Helper()

	gethBinary := p.GethBinary
	if gethBinary == "" {
		gethBinary = os.Getenv("NITRO_TEST_L1_GETH")
	}

	usesCustomGethBinary := gethBinary != ""
	usesModifiedForkSchedule := p.GenesisOverrides != nil

	if gethBinary == "" {
		gethBinary = pinnedGethBinary(p.Fork)
	}
	spec := forkSpecFor(t, p.Fork)
	devGenesis := dumpDevGenesis(t, gethBinary)
	if !usesCustomGethBinary || !usesModifiedForkSchedule {
		// this is a staleness alarm: it pins the fork schedule of the pinned geth's developer genesis
		// so we notice when a pin bump changes it.
		require.ElementsMatch(t, spec.ExpectedDevForkSchedule, extractForkTimes(t, devGenesis),
			"unexpected geth developer genesis for times for l1-mode='%s', does upstream geth pin needs to be updated?", ForkName(p.Fork))
	}

	overrides := &genesisOverrides{t: t, genesis: devGenesis}
	for addr, balance := range p.Alloc {
		overrides.WithBalance(addr, balance)
	}
	if p.BaseFee != nil {
		devGenesis["baseFeePerGas"] = hexutil.EncodeBig(p.BaseFee)
	}
	if p.Coinbase != (common.Address{}) {
		devGenesis["coinbase"] = p.Coinbase.Hex()
	}
	devGenesis = overrides.
		WithGasLimit(GasLimit).
		WithConfigOverrides(genesisConfigOverrides(spec, p.GenesisOverrides)).genesis

	dataDir := t.TempDir()
	ipcFile, err := os.CreateTemp("", "nitro-l1-*.ipc")
	require.NoError(t, err, "creating the IPC path")
	ipcPath := ipcFile.Name()
	require.NoError(t, ipcFile.Close(), "closing the IPC placeholder")
	require.NoError(t, os.Remove(ipcPath), "removing the IPC placeholder")
	t.Cleanup(func() {
		if err := os.Remove(ipcPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Logf("Could not remove external geth IPC socket: %v", err)
		}
	})
	genesisPath := writeGenesis(t, devGenesis, dataDir)
	initArgs := []string{"init", "--datadir", dataDir, genesisPath}
	if initOutput, err := exec.Command(gethBinary, initArgs...).CombinedOutput(); err != nil { // #nosec G702
		t.Fatalf("Could not initialize external geth genesis: %v\n%s", err, initOutput)
	}

	// Dev mode registers only the simulated beacon APIs, so run a regular node
	// instead: it serves both the testing and engine namespaces over IPC, and
	// the engine API is what ReorgTo needs to rewind the head without
	// truncating the abandoned blocks.
	var gethLog synchronizedBuffer
	runArgs := []string{
		"--syncmode", "full",
		"--nodiscover",
		"--maxpeers", "0",
		"--port", "0",
		"--nat", "none",
		"--authrpc.port", "0",
		"--miner.gaslimit", strconv.FormatUint(GasLimit, 10),
		"--rpc.gascap", strconv.FormatUint(GasLimit, 10),
		"--rpc.txfeecap", "0",
		// Reorg tests deliberately rewind further than the default 32-block
		// engine API limit.
		"--engine.maxreorgdepth", "0",
		// Otherwise geth's local-transaction tracker resubmits every transaction
		// a reorg rolled back, on a timer, long after the test sent it.
		"--txpool.nolocals",
		"--datadir", dataDir,
		"--ipcpath", ipcPath,
		"--verbosity", "4",
	}
	cmd := exec.Command(gethBinary, runArgs...) // #nosec G702
	cmd.Stdout = &gethLog
	cmd.Stderr = &gethLog
	require.NoError(t, cmd.Start(), "starting external geth")

	var processErr error
	processExited := make(chan struct{})
	go func() {
		processErr = cmd.Wait()
		close(processExited)
	}()

	var rpcClient *rpc.Client
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			if t.Failed() {
				t.Logf("External geth log tail:\n%s", gethLog.tail(logTailBytes))
			}
			if rpcClient != nil {
				rpcClient.Close()
			}
			select {
			case <-processExited:
				return
			default:
			}
			if err := cmd.Process.Signal(os.Interrupt); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Logf("Could not interrupt external geth: %v", err)
			}
			select {
			case <-processExited:
			case <-time.After(shutdownTimeout):
				if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					t.Logf("Could not kill external geth: %v", err)
				}
				<-processExited
			}
		})
	}
	t.Cleanup(cleanup)

	startupCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	for rpcClient == nil {
		select {
		case <-processExited:
			t.Fatalf("External geth exited during startup: %v\n%s", processErr, gethLog.tail(logTailBytes))
		case <-startupCtx.Done():
			t.Fatalf("Timed out waiting for external geth IPC: %v\n%s", startupCtx.Err(), gethLog.tail(logTailBytes))
		default:
		}
		client, err := rpc.DialIPC(startupCtx, ipcPath)
		if err == nil {
			rpcClient = client
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	chainID, err := ethclient.NewClient(rpcClient).ChainID(startupCtx)
	require.NoError(t, err, "reading the external L1 chain ID")
	if chainID.Cmp(ChainID) != 0 {
		t.Fatalf("Unexpected external L1 chain ID: got %s, want %s", chainID, ChainID)
	}
	logFork(t, startupCtx, rpcClient, p.Fork, gethBinary)

	markSynced(t, startupCtx, rpcClient)
	var httpEndpoint string
	if p.HTTP {
		httpEndpoint, err = startHTTP(startupCtx, rpcClient, freeAddr)
		if err != nil {
			select {
			case <-processExited:
				t.Fatalf("External geth exited before serving HTTP: %v\n%s", processErr, gethLog.tail(logTailBytes))
			default:
				t.Fatalf("Could not start external geth HTTP: %v\n%s", err, gethLog.tail(logTailBytes))
			}
		}
	}
	blobReader := &BlobReader{blobs: make(map[common.Hash]kzg4844.Blob)}
	miningClient := newMiningClient(rpcClient, blobReader)
	return &L1{
		Client:       ethclient.NewClient(miningClient),
		GethClient:   gethclient.New(rpcClient),
		MiningClient: miningClient,
		BlobReader:   blobReader,
		HTTPEndpoint: httpEndpoint,
		Close:        cleanup,
	}
}

const httpStartAttempts = 5

// startHTTP starts geth's HTTP server over IPC on an address from pickAddr.
// It picks again only when another listener took the picked address first.
func startHTTP(ctx context.Context, client rpc.ClientInterface, pickAddr func() (*net.TCPAddr, error)) (string, error) {
	var err error
	for range httpStartAttempts {
		var addr *net.TCPAddr
		if addr, err = pickAddr(); err != nil {
			return "", err
		}
		var started bool
		err = client.CallContext(ctx, &started, "admin_startHTTP", addr.IP.String(), addr.Port)
		if err == nil {
			return "http://" + addr.String(), nil
		}
		if !strings.Contains(err.Error(), "address already in use") {
			return "", err
		}
	}
	return "", fmt.Errorf("after %d attempts: %w", httpStartAttempts, err)
}

func freeAddr() (*net.TCPAddr, error) {
	listener, err := testhelpers.FreeTCPPortListener()
	if err != nil {
		return nil, err
	}
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		return nil, errors.Join(fmt.Errorf("listener address %v is not TCP", listener.Addr()), listener.Close())
	}
	return addr, listener.Close()
}

// dumpDevGenesis parses the geth binary's developer genesis preset, the base
// both the genesis file and the pin staleness check derive from.
func dumpDevGenesis(t testing.TB, gethBinary string) map[string]interface{} {
	t.Helper()
	devGenesis, err := exec.Command(gethBinary, "--dev", "dumpgenesis").Output() // #nosec G702
	require.NoError(t, err, "could not dump the developer genesis")
	var genesis map[string]interface{}
	require.NoError(t, json.Unmarshal(devGenesis, &genesis), "decoding the developer genesis")
	return genesis
}

// genesisConfigOverrides layers the test's overrides on top of the preset's
// forkScheduleOverrides from l1-forks.json. The test wins per key, so it
// states only what it changes. A nil preset entry (JSON null) deletes the key
// from the developer genesis chain config; it is stored as an untyped nil
// because WithConfigOverrides deletes on `== nil`, which a boxed
// (*uint64)(nil) would not satisfy.
func genesisConfigOverrides(
	spec forkSpec,
	testOverrides map[string]interface{},
) map[string]interface{} {
	merged := make(map[string]interface{}, len(spec.ForkScheduleOverrides)+len(testOverrides))
	for key, value := range spec.ForkScheduleOverrides {
		if value == nil {
			merged[key] = nil
		} else {
			merged[key] = *value
		}
	}
	maps.Copy(merged, testOverrides)
	return merged
}

type genesisOverrides struct {
	t       testing.TB
	genesis map[string]interface{}
}

func (o *genesisOverrides) WithBalance(
	addr common.Address,
	balance *big.Int,
) *genesisOverrides {
	o.t.Helper()
	alloc, ok := o.genesis["alloc"].(map[string]interface{})
	if !ok {
		o.t.Fatal("Developer genesis has no alloc")
	}
	alloc[addr.Hex()] = map[string]interface{}{"balance": hexutil.EncodeBig(balance)}
	return o
}

func (o *genesisOverrides) WithGasLimit(gasLimit uint64) *genesisOverrides {
	o.genesis["gasLimit"] = hexutil.Uint64(gasLimit).String()
	return o
}

func (o *genesisOverrides) WithConfigOverrides(
	overrides map[string]interface{},
) *genesisOverrides {
	o.t.Helper()
	config, ok := o.genesis["config"].(map[string]interface{})
	if !ok {
		o.t.Fatal("Developer genesis has no chain config")
	}
	for key, value := range overrides {
		if value == nil {
			delete(config, key)
		} else {
			config[key] = value
		}
	}
	return o
}

func writeGenesis(t testing.TB, genesis map[string]interface{}, dataDir string) string {
	t.Helper()
	genesisPath := filepath.Join(dataDir, "genesis.json")
	encoded, err := json.Marshal(genesis)
	require.NoError(t, err, "encoding the genesis")
	require.NoError(t, os.WriteFile(genesisPath, encoded, 0o600), "writing the genesis")
	return genesisPath
}

func extractForkTimes(t testing.TB, genesis map[string]interface{}) []string {
	t.Helper()
	config, ok := genesis["config"].(map[string]interface{})
	if !ok {
		t.Fatal("Genesis has no chain config")
	}
	var forkTimes []string
	for key := range config {
		if len(key) > len("Time") && strings.HasSuffix(key, "Time") {
			forkTimes = append(forkTimes, key)
		}
	}
	return forkTimes
}

func logFork(t testing.TB, ctx context.Context, rpcClient *rpc.Client, fork forks.Fork, gethBinary string) {
	t.Helper()
	var gethVersion string
	require.NoError(t, rpcClient.CallContext(ctx, &gethVersion, "web3_clientVersion"), "web3_clientVersion")
	t.Logf("l1-fork=%s l1-geth=%s l1-geth-version=%s", ForkName(fork), gethBinary, gethVersion)
}

// markSynced issues a forkchoice update to the current head. The no-op update
// flips geth's synced flag, without which the engine API silently ignores
// forkchoice updates that rewind the head (see
// eth/catalyst.(*ConsensusAPI).forkchoiceUpdated).
func markSynced(t testing.TB, ctx context.Context, rpcClient *rpc.Client) {
	t.Helper()
	head, err := ethclient.NewClient(rpcClient).HeaderByNumber(ctx, nil)
	require.NoError(t, err, "reading the external L1 head")
	var response engine.ForkChoiceResponse
	require.NoError(t, rpcClient.CallContext(
		ctx,
		&response,
		"engine_forkchoiceUpdatedV3",
		engine.ForkchoiceStateV1{HeadBlockHash: head.Hash()},
		nil,
	), "priming forkchoice update")
	if response.PayloadStatus.Status != engine.VALID {
		t.Fatalf("Priming forkchoice update returned status %s", response.PayloadStatus.Status)
	}
}
