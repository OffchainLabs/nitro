// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethclient/gethclient"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/util/containers"
)

const (
	externalL1StartupTimeout  = 30 * time.Second
	externalL1ShutdownTimeout = 5 * time.Second
	// externalL1CallTimeout is the unscaled bound applied by externalL1CallCtx,
	// so a stalled geth fails a polling loop's own deadline instead of hanging
	// the package.
	externalL1CallTimeout  = 5 * time.Second
	externalL1LogTailBytes = 16 * 1024
	externalL1GasLimit     = 150_000_000
	// Amsterdam charges 120 state bytes at 1,530 gas each when a value
	// transfer creates its recipient, in addition to the legacy 21,000 gas.
	amsterdamNewAccountTransferGas = params.TxGas + 120*1_530
	externalL1DelayedMessageGas    = 250_000
)

// go does not accept big.Int constants
func externalL1FaucetBalance() *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(45), nil)
}

// externalL1CallCtx bounds one RPC, scaled the way pollUntil scales the
// surrounding loop so slow hardware widens both together.
func externalL1CallCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, time.Duration(float64(externalL1CallTimeout)*getTestTimeoutScale()))
}

type synchronizedBuffer struct {
	mu sync.Mutex
	b  [externalL1LogTailBytes]byte
	// next is the position of the next byte to overwrite. Once the buffer is
	// full, it also identifies the oldest retained byte.
	next int
	size int
}

type externalL1MiningClient struct {
	// sealing serializes send-and-commit sequences; read-only RPCs do not take
	// it, so a stalled call cannot block callers that carry their own deadline.
	// Must be built via newExternalL1MiningClient: a zero-valued nil channel
	// would block acquireSealing/releaseSealing forever.
	sealing    chan struct{}
	inner      rpc.ClientInterface
	blobReader *externalL1BlobReader
	timeOffset atomic.Int64
	// Recorded before the commit RPC returns, so a response lost to a deadline
	// does not lose the fact that the head jumped.
	committedHeadTime atomic.Int64
}

func newExternalL1MiningClient(inner rpc.ClientInterface, blobReader *externalL1BlobReader) *externalL1MiningClient {
	return &externalL1MiningClient{
		sealing:    make(chan struct{}, 1),
		inner:      inner,
		blobReader: blobReader,
	}
}

func (c *externalL1MiningClient) acquireSealing(ctx context.Context) error {
	select {
	case c.sealing <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *externalL1MiningClient) releaseSealing() {
	<-c.sealing
}

// Derived from the committed timestamp rather than timeOffset, so rolling back
// a jump whose commit failed cannot also switch this off.
func (c *externalL1MiningClient) headAheadOfWallClock() bool {
	return c.committedHeadTime.Load() > time.Now().Unix()
}

// AdvanceTime makes future blocks at least d newer and immediately seals an
// empty block. It lets transition tests cross timestamp-activated L1 forks.
func (c *externalL1MiningClient) AdvanceTime(ctx context.Context, d time.Duration) error {
	if err := c.acquireSealing(ctx); err != nil {
		return err
	}
	defer c.releaseSealing()
	c.timeOffset.Add(int64(d))
	empty := []hexutil.Bytes{}
	_, err := c.commitBlock(ctx, &empty)
	if err != nil {
		// Undo: a retrying caller would otherwise compound this offset per attempt.
		c.timeOffset.Add(-int64(d))
	}
	return err
}

type externalL1BlobReader struct {
	mu sync.RWMutex
	// Versioned hashes are content-addressed (the hash commits to the blob),
	// so a flat index is correct regardless of which block carried the tx.
	// This also handles multiple blob txs landing in a single block, which a
	// per-block index recorded at submission time mis-attributed.
	blobs map[common.Hash]kzg4844.Blob
}

func (r *externalL1BlobReader) Initialize(context.Context) error {
	return nil
}

func (r *externalL1BlobReader) GetBlobs(_ context.Context, blockHash common.Hash, versionedHashes []common.Hash) ([]kzg4844.Blob, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	blobs := make([]kzg4844.Blob, len(versionedHashes))
	for i, versionedHash := range versionedHashes {
		blob, ok := r.blobs[versionedHash]
		if !ok {
			return nil, fmt.Errorf("blob %s not found (requested for L1 block %s)", versionedHash, blockHash)
		}
		blobs[i] = blob
	}
	return blobs, nil
}

func (r *externalL1BlobReader) record(txs []*types.Transaction) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, tx := range txs {
		sidecar := tx.BlobTxSidecar()
		if sidecar == nil {
			continue
		}
		for i, versionedHash := range tx.BlobHashes() {
			if i < len(sidecar.Blobs) {
				r.blobs[versionedHash] = sidecar.Blobs[i]
			}
		}
	}
}

func (c *externalL1MiningClient) CallContext(ctx context.Context, result interface{}, method string, args ...interface{}) error {
	var sentTx *types.Transaction
	var sentRaw hexutil.Bytes
	if method == "eth_sendRawTransaction" {
		var err error
		sentTx, sentRaw, err = transactionFromRPCArgs(args)
		if err != nil {
			return err
		}
		if err := c.acquireSealing(ctx); err != nil {
			return err
		}
		defer c.releaseSealing()
	}
	var finalizedTag string
	for _, arg := range args {
		if blockTag, ok := arg.(string); ok && blockTag == "finalized" {
			var latest hexutil.Uint64
			if err := c.inner.CallContext(ctx, &latest, "eth_blockNumber"); err != nil {
				return err
			}
			finalizedTag = hexutil.EncodeUint64(uint64(latest) / 32 * 32)
			break
		}
	}
	for i, arg := range args {
		if blockTag, ok := arg.(string); ok {
			switch blockTag {
			case "safe":
				args[i] = "latest"
			case "finalized":
				args[i] = finalizedTag
			}
		}
	}
	// After a time jump the head may be ahead of wall clock. Because this
	// harness mines submissions synchronously, latest and pending balances are
	// equivalent and latest avoids geth rejecting the future pending block.
	if method == "eth_getBalance" && c.headAheadOfWallClock() && len(args) == 2 {
		if blockTag, ok := args[1].(string); ok && blockTag == "pending" {
			args[1] = "latest"
		}
	}
	if err := c.inner.CallContext(ctx, result, method, args...); err != nil {
		return err
	}
	if method == "eth_sendRawTransaction" {
		c.blobReader.record([]*types.Transaction{sentTx})
		_, err := c.commitSentTransactions(ctx, []hexutil.Bytes{sentRaw})
		return err
	}
	return nil
}

// commitSentTransactions mines the just-accepted transactions into a block by
// forcing their inclusion. Relying on pool-based selection instead would race
// geth's asynchronous txpool promotion and occasionally mine an empty block.
// Forced inclusion fails for legitimately stale transactions (e.g. a replaced
// nonce), so fall back to pool selection in that case. If the fallback fails
// too, the returned error reports both failures.
func (c *externalL1MiningClient) commitSentTransactions(ctx context.Context, rawTxs []hexutil.Bytes) (common.Hash, error) {
	blockHash, err := c.commitBlock(ctx, &rawTxs)
	if err == nil {
		return blockHash, nil
	}
	log.Info("External L1: geth refused to force the sent transactions into a block, mining from its pool instead", "sentTxs", len(rawTxs), "err", err)
	blockHash, fallbackErr := c.commitBlock(ctx, nil)
	if fallbackErr != nil {
		return common.Hash{}, fmt.Errorf("forced inclusion failed (%w) and pool fallback failed: %w", err, fallbackErr)
	}
	return blockHash, nil
}

func transactionFromRPCArgs(args []interface{}) (*types.Transaction, hexutil.Bytes, error) {
	if len(args) != 1 {
		return nil, nil, fmt.Errorf("eth_sendRawTransaction expected one argument, got %d", len(args))
	}
	raw, ok := args[0].(string)
	if !ok {
		return nil, nil, fmt.Errorf("eth_sendRawTransaction argument has type %T, want string", args[0])
	}
	encoded, err := hexutil.Decode(raw)
	if err != nil {
		return nil, nil, err
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(encoded); err != nil {
		return nil, nil, err
	}
	return tx, encoded, nil
}

func (c *externalL1MiningClient) EthSubscribe(ctx context.Context, channel interface{}, args ...interface{}) (*rpc.ClientSubscription, error) {
	return c.inner.EthSubscribe(ctx, channel, args...)
}

func (c *externalL1MiningClient) BatchCallContext(ctx context.Context, batch []rpc.BatchElem) error {
	var sentTxs []*types.Transaction
	var sentRaws []hexutil.Bytes
	for _, elem := range batch {
		if elem.Method == "eth_sendRawTransaction" {
			tx, raw, err := transactionFromRPCArgs(elem.Args)
			if err != nil {
				return err
			}
			sentTxs = append(sentTxs, tx)
			sentRaws = append(sentRaws, raw)
		}
	}
	if len(sentRaws) > 0 {
		if err := c.acquireSealing(ctx); err != nil {
			return err
		}
		defer c.releaseSealing()
	}
	if err := c.inner.BatchCallContext(ctx, batch); err != nil {
		return err
	}
	var acceptedTxs []*types.Transaction
	var acceptedRaws []hexutil.Bytes
	sent := 0
	for _, elem := range batch {
		if elem.Method != "eth_sendRawTransaction" {
			continue
		}
		if elem.Error == nil {
			acceptedTxs = append(acceptedTxs, sentTxs[sent])
			acceptedRaws = append(acceptedRaws, sentRaws[sent])
		}
		sent++
	}
	if len(acceptedRaws) > 0 {
		c.blobReader.record(acceptedTxs)
		_, err := c.commitSentTransactions(ctx, acceptedRaws)
		return err
	}
	return nil
}

func (c *externalL1MiningClient) Close() {
	c.inner.Close()
}

func (c *externalL1MiningClient) CommitTransactions(ctx context.Context, txs []*types.Transaction) error {
	if err := c.acquireSealing(ctx); err != nil {
		return err
	}
	defer c.releaseSealing()
	rawTxs := make([]hexutil.Bytes, 0, len(txs))
	for _, tx := range txs {
		rawTx, err := tx.MarshalBinary()
		if err != nil {
			return err
		}
		rawTxs = append(rawTxs, rawTx)
	}
	_, err := c.commitBlock(ctx, &rawTxs)
	if err == nil {
		c.blobReader.record(txs)
	}
	return err
}

// commitBlock seals one block on top of the current head. Passing the
// transactions forces their inclusion. Relying on pool-based selection instead
// would race geth's asynchronous txpool promotion and occasionally mine an
// empty block. Inclusion is strict: if any listed transaction is invalid, geth
// mines nothing and returns the rejection. A nil list lets geth pick from its
// pool.
func (c *externalL1MiningClient) commitBlock(ctx context.Context, txs *[]hexutil.Bytes) (common.Hash, error) {
	header, err := ethclient.NewClient(c.inner).HeaderByNumber(ctx, nil)
	if err != nil {
		return common.Hash{}, err
	}
	timestamp := max(header.Time+1, uint64(time.Now().Add(time.Duration(c.timeOffset.Load())).Unix())) // #nosec G115 -- current Unix time is non-negative
	c.committedHeadTime.Store(int64(timestamp))                                                        // #nosec G115 -- a Unix second count fits an int64
	slotNumber := uint64(0)
	if header.SlotNumber != nil {
		slotNumber = *header.SlotNumber + 1
	}
	beaconRoot := common.Hash{}
	attributes := engine.PayloadAttributes{
		Timestamp:             timestamp,
		Random:                header.Hash(),
		SuggestedFeeRecipient: header.Coinbase,
		Withdrawals:           []*types.Withdrawal{},
		BeaconRoot:            &beaconRoot,
		SlotNumber:            &slotNumber,
	}
	var blockHash common.Hash
	err = c.inner.CallContext(ctx, &blockHash, "testing_commitBlockV1", attributes, txs, nil)
	return blockHash, err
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

type ExternalL1Params struct {
	// Info is the L1 test info to use; nil creates a fresh NewL1TestInfo.
	Info *BlockchainTestInfo
	// GethBinary optionally selects a specific geth binary. Empty means
	// "resolve it": NITRO_TEST_L1_GETH first, then the pinned binary for Fork.
	GethBinary string
	// Fork selects the L1 fork preset the external geth runs with.
	Fork forks.Fork
	// WithClientWrapper wraps the returned client so tests can intercept and
	// stall L1 RPC traffic.
	WithClientWrapper bool
	// GenesisOverrides is layered on top of the fork preset's
	// forkScheduleOverrides from l1-forks.json and merged into the genesis
	// chain config. The caller wins per key; a nil value deletes the key.
	GenesisOverrides map[string]interface{}
}

type ExternalL1 struct {
	Info          *BlockchainTestInfo
	Client        *ethclient.Client
	GethClient    *gethclient.Client
	ClientWrapper *ClientWrapper // nil unless WithClientWrapper was set
	MiningClient  *externalL1MiningClient
	BlobReader    containers.Option[daprovider.BlobReader]
	// Close shuts down the geth process. It is idempotent and also registered
	// via t.Cleanup.
	Close func()
}

func CreateExternalL1(t *testing.T, ctx context.Context, params ExternalL1Params) *ExternalL1 {
	t.Helper()

	l1info := params.Info
	fork := params.Fork
	if l1info == nil {
		l1info = NewL1TestInfo(t)
	}
	if !l1info.HasAccount("Faucet") {
		l1info.GenerateAccount("Faucet")
	}
	for _, acct := range DefaultChainAccounts {
		if !l1info.HasAccount(acct) {
			l1info.GenerateAccount(acct)
		}
	}
	gethBinary := params.GethBinary
	if gethBinary == "" {
		gethBinary = os.Getenv("NITRO_TEST_L1_GETH")
	}

	usesCustomGethBinary := gethBinary != ""
	usesModifiedForkSchedule := params.GenesisOverrides != nil

	if gethBinary == "" {
		gethBinary = resolveExternalL1GethBinary(t, fork)
	}
	spec := externalL1ForkSpecFor(t, fork)
	devGenesis := dumpExternalL1DevGenesis(t, gethBinary)
	if !usesCustomGethBinary || !usesModifiedForkSchedule {
		// this is a staleness alarm: it pins the fork schedule of the pinned geth's developer genesis
		// so we notice when a pin bump changes it.
		require.ElementsMatch(t, spec.ExpectedDevForkSchedule, extractForkTimes(t, devGenesis),
			"unexpected geth developer genesis for times for l1-mode='%s', does upstream geth pin needs to be updated?", externalL1ForkName(fork))
	}

	devGenesis = overrideGenesis(t, devGenesis). //
							WithFaucetBalance(l1info.GetAddress("Faucet"), externalL1FaucetBalance()).
							WithGasLimit(externalL1GasLimit).
							WithConfigOverrides(externalL1GenesisConfigOverrides(spec, params.GenesisOverrides)).genesis

	// Only the Amsterdam fork changes account-creation cost. A caller-owned
	// schedule on the osaka fork (e.g. the Osaka->BPO1 transition test) keeps
	// the 21,000 gas baseline.
	if fork >= forks.Amsterdam {
		l1info.TransferGas = max(l1info.TransferGas, uint64(amsterdamNewAccountTransferGas))
		l1info.NewAccountTransferGas = amsterdamNewAccountTransferGas
	}

	dataDir := t.TempDir()
	ipcFile, err := os.CreateTemp("", "nitro-l1-*.ipc")
	Require(t, err)
	ipcPath := ipcFile.Name()
	Require(t, ipcFile.Close())
	Require(t, os.Remove(ipcPath))
	t.Cleanup(func() {
		if err := os.Remove(ipcPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Logf("Could not remove external geth IPC socket: %v", err)
		}
	})
	genesisPath := writeExternalL1Genesis(t, devGenesis, dataDir)
	initArgs := []string{"init", "--datadir", dataDir, genesisPath}
	if initOutput, err := exec.Command(gethBinary, initArgs...).CombinedOutput(); err != nil {
		t.Fatalf("Could not initialize external geth genesis: %v\n%s", err, initOutput)
	}

	// Dev mode registers only the simulated beacon APIs, so run a regular node
	// instead: it serves both the testing and engine namespaces over IPC, and
	// the engine API is what ReorgToOldBlock needs to rewind the head without
	// truncating the abandoned blocks.
	var gethLog synchronizedBuffer
	runArgs := []string{
		"--syncmode", "full",
		"--nodiscover",
		"--maxpeers", "0",
		"--port", "0",
		"--nat", "none",
		"--authrpc.port", "0",
		"--miner.gaslimit", strconv.FormatUint(externalL1GasLimit, 10),
		"--rpc.gascap", strconv.FormatUint(externalL1GasLimit, 10),
		"--rpc.txfeecap", "0",
		// Reorg tests deliberately rewind further than the default 32-block
		// engine API limit.
		"--engine.maxreorgdepth", "0",
		// --txpool.nolocals applies to every external-L1 test: SendTx now surfaces
		// the temporary rejects from core/txpool/locals/errors.go instead of the
		// tracker retrying them. Unlikely at the fee caps these tests use.
		//
		// Otherwise geth's local-transaction tracker resubmits every transaction
		// a reorg rolled back, on a timer, long after the test sent it.
		"--txpool.nolocals",
		"--datadir", dataDir,
		"--ipcpath", ipcPath,
		"--verbosity", "4",
	}
	cmd := exec.Command(gethBinary, runArgs...)
	cmd.Stdout = &gethLog
	cmd.Stderr = &gethLog
	Require(t, cmd.Start())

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
				t.Logf("External geth log tail:\n%s", gethLog.tail(externalL1LogTailBytes))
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
			case <-time.After(externalL1ShutdownTimeout):
				if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					t.Logf("Could not kill external geth: %v", err)
				}
				<-processExited
			}
		})
	}
	t.Cleanup(cleanup)

	startupCtx, cancel := context.WithTimeout(ctx, externalL1StartupTimeout)
	defer cancel()
	for rpcClient == nil {
		select {
		case <-processExited:
			t.Fatalf("External geth exited during startup: %v\n%s", processErr, gethLog.tail(externalL1LogTailBytes))
		case <-startupCtx.Done():
			t.Fatalf("Timed out waiting for external geth IPC: %v\n%s", startupCtx.Err(), gethLog.tail(externalL1LogTailBytes))
		default:
		}
		client, err := rpc.DialIPC(startupCtx, ipcPath)
		if err == nil {
			rpcClient = client
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	gethClient := gethclient.New(rpcClient)
	client := ethclient.NewClient(rpcClient)
	chainID, err := client.ChainID(startupCtx)
	Require(t, err)
	if chainID.Cmp(bigChainID1337) != 0 {
		t.Fatalf("Unexpected external L1 chain ID: got %s, want %s", chainID, bigChainID1337)
	}
	logL1Fork(t, startupCtx, rpcClient, fork, gethBinary)

	markExternalL1Synced(t, startupCtx, rpcClient)
	blobReader := &externalL1BlobReader{blobs: make(map[common.Hash]kzg4844.Blob)}
	miningClient := newExternalL1MiningClient(rpcClient, blobReader)
	client = ethclient.NewClient(miningClient)

	var fundingTxs []*types.Transaction
	externalAccountBalance := new(big.Int).Exp(big.NewInt(10), big.NewInt(36), nil)
	for _, acct := range DefaultChainAccounts {
		fundingTxs = append(fundingTxs, l1info.PrepareTx(
			"Faucet",
			acct,
			l1info.NewAccountTransferGas,
			new(big.Int).Set(externalAccountBalance),
			nil,
		))
	}
	faucetAddress := l1info.GetAddress("Faucet")
	for _, account := range l1info.ArbInitData.Accounts {
		if account.Addr == faucetAddress || account.EthBalance == nil || account.EthBalance.Sign() == 0 {
			continue
		}
		address := account.Addr
		fundingTxs = append(fundingTxs, l1info.PrepareTxTo(
			"Faucet",
			&address,
			l1info.NewAccountTransferGas,
			new(big.Int).Set(account.EthBalance),
			nil,
		))
	}
	SendWaitTestTransactions(t, ctx, client, fundingTxs)

	var clientWrapper *ClientWrapper
	if params.WithClientWrapper {
		clientWrapper = NewClientWrapper(miningClient, l1info)
		client = ethclient.NewClient(clientWrapper)
	}
	return &ExternalL1{
		Info:          l1info,
		Client:        client,
		GethClient:    gethClient,
		ClientWrapper: clientWrapper,
		MiningClient:  miningClient,
		BlobReader:    containers.Some[daprovider.BlobReader](blobReader),
		Close:         cleanup,
	}
}

var bigChainID1337 = new(big.Int).SetUint64(1337)

// dumpExternalL1DevGenesis parses the geth binary's developer genesis preset,
// the base both the genesis file and the pin staleness check derive from.
func dumpExternalL1DevGenesis(t *testing.T, gethBinary string) map[string]interface{} {
	t.Helper()
	devGenesis, err := exec.Command(gethBinary, "--dev", "dumpgenesis").Output()
	Require(t, err, "could not dump the developer genesis")
	var genesis map[string]interface{}
	Require(t, json.Unmarshal(devGenesis, &genesis))
	return genesis
}

// externalL1GenesisConfigOverrides layers the test's overrides on top of the
// preset's forkScheduleOverrides from l1-forks.json. The test wins per key, so
// it states only what it changes. A nil preset entry (JSON null) deletes the
// key from the developer genesis chain config; it is stored as an untyped nil
// because WithConfigOverrides deletes on `== nil`, which a boxed (*uint64)(nil)
// would not satisfy.
func externalL1GenesisConfigOverrides(
	spec externalL1ForkSpec,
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
	t       *testing.T
	genesis map[string]interface{}
}

func overrideGenesis(t *testing.T, genesis map[string]interface{}) *genesisOverrides {
	return &genesisOverrides{
		t:       t,
		genesis: genesis,
	}
}

func (o *genesisOverrides) WithFaucetBalance(
	faucet common.Address,
	balance *big.Int,
) *genesisOverrides {
	o.t.Helper()
	alloc, ok := o.genesis["alloc"].(map[string]interface{})
	if !ok {
		o.t.Fatal("Developer genesis has no alloc")
	}
	alloc[faucet.Hex()] = map[string]interface{}{"balance": hexutil.EncodeBig(balance)}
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

func writeExternalL1Genesis(t *testing.T, genesis map[string]interface{}, dataDir string) string {
	t.Helper()
	genesisPath := filepath.Join(dataDir, "genesis.json")
	encoded, err := json.Marshal(genesis)
	Require(t, err)
	Require(t, os.WriteFile(genesisPath, encoded, 0o600))
	return genesisPath
}

// externalL1ForkName is the lowercase preset name used at the string
// boundaries: the l1-<name> binary directory, the l1-fork= log label, and the
// CI matrix values.
func externalL1ForkName(fork forks.Fork) string {
	return strings.ToLower(fork.String())
}

// resolveExternalL1GethBinary returns the pinned geth binary for the fork
// preset, one pin per l1-forks.json entry (see build-upstream-geth in the
// Makefile).
func resolveExternalL1GethBinary(t *testing.T, fork forks.Fork) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not locate the repository root for the default external geth; run make build-upstream-geth and set NITRO_TEST_L1_GETH")
	}
	return filepath.Join(filepath.Dir(filepath.Dir(filename)), "target", "bin", "l1-"+externalL1ForkName(fork), "geth")
}

// externalL1ForkSpec mirrors one entry of l1-forks.json, the single source
// for the tested fork presets. The file is an ordered list; its first entry
// is the default preset. The geth pin is also read by the Makefile and the
// nightly pin-freshness check; the harness uses the fork schedule the pinned
// geth's developer genesis is expected to carry and the fork-time overrides
// to apply on top of it.
type externalL1ForkSpec struct {
	Name                    string   `json:"name"`
	GethPin                 string   `json:"gethPin"`
	ExpectedDevForkSchedule []string `json:"expectedDevForkSchedule"`
	// ForkScheduleOverrides maps fork names to their activation times.
	// A JSON null deletes the corresponding developer-genesis config key.
	ForkScheduleOverrides map[string]*uint64 `json:"forkScheduleOverrides"`
}

func loadExternalL1ForkSpecs(t *testing.T) []externalL1ForkSpec {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not locate the repository root for l1-forks.json")
	}
	path := filepath.Join(filepath.Dir(filepath.Dir(filename)), "l1-forks.json")
	data, err := os.ReadFile(path)
	Require(t, err)
	var specs []externalL1ForkSpec
	Require(t, json.Unmarshal(data, &specs), "l1-forks.json must be a list of fork presets")
	if len(specs) == 0 {
		t.Fatal("l1-forks.json defines no fork presets")
	}
	seen := make(map[string]struct{}, len(specs))
	for i, spec := range specs {
		if spec.Name == "" {
			t.Fatalf("l1-forks.json entry %d has an empty name", i)
		}
		if _, dup := seen[spec.Name]; dup {
			t.Fatalf("l1-forks.json has more than one entry named %q", spec.Name)
		}
		seen[spec.Name] = struct{}{}
	}
	return specs
}

func externalL1ForkSpecFor(t *testing.T, fork forks.Fork) externalL1ForkSpec {
	t.Helper()
	name := externalL1ForkName(fork)
	for _, spec := range loadExternalL1ForkSpecs(t) {
		if spec.Name == name {
			return spec
		}
	}
	t.Fatalf("l1-forks.json has no entry named %q", name)
	panic("unreachable")
}

// externalL1ForkFromName maps a preset name back to geth's typed fork
// constant. It scans the constants from Frontier upward until geth stops
// recognising the value, so no fork is named here.
func externalL1ForkFromName(name string) (forks.Fork, bool) {
	unknown := forks.Fork(-1).String()
	for f := forks.Frontier; f.String() != unknown; f++ {
		if externalL1ForkName(f) == name {
			return f, true
		}
	}
	return 0, false
}

func extractForkTimes(t *testing.T, genesis map[string]interface{}) []string {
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

func logL1Fork(t *testing.T, ctx context.Context, rpcClient *rpc.Client, fork forks.Fork, gethBinary string) {
	t.Helper()
	var gethVersion string
	Require(t, rpcClient.CallContext(ctx, &gethVersion, "web3_clientVersion"))
	t.Logf("l1-fork=%s l1-geth=%s l1-geth-version=%s", externalL1ForkName(fork), gethBinary, gethVersion)
}

// markExternalL1Synced issues a forkchoice update to the current head. The
// no-op update flips geth's synced flag, without which the engine API
// silently ignores forkchoice updates that rewind the head (see
// eth/catalyst.(*ConsensusAPI).forkchoiceUpdated).
func markExternalL1Synced(t *testing.T, ctx context.Context, rpcClient *rpc.Client) {
	t.Helper()
	head, err := ethclient.NewClient(rpcClient).HeaderByNumber(ctx, nil)
	Require(t, err)
	var response engine.ForkChoiceResponse
	Require(t, rpcClient.CallContext(
		ctx,
		&response,
		"engine_forkchoiceUpdatedV3",
		engine.ForkchoiceStateV1{HeadBlockHash: head.Hash()},
		nil,
	))
	if response.PayloadStatus.Status != engine.VALID {
		t.Fatalf("Priming forkchoice update returned status %s", response.PayloadStatus.Status)
	}
}

func verifyExternalL1Header(t *testing.T, ctx context.Context, rpcClient rpc.ClientInterface, fork forks.Fork) {
	t.Helper()
	var block map[string]json.RawMessage
	Require(t, rpcClient.CallContext(ctx, &block, "eth_getBlockByNumber", "latest", false))
	if fork >= forks.Amsterdam {
		for _, field := range []string{"blockAccessListHash", "slotNumber"} {
			value, ok := block[field]
			if !ok || len(value) == 0 || strings.TrimSpace(string(value)) == "null" {
				t.Fatalf("External L1 latest block does not contain a non-null %s field", field)
			}
		}
	}
	var rpcHash common.Hash
	Require(t, json.Unmarshal(block["hash"], &rpcHash))
	header, err := ethclient.NewClient(rpcClient).HeaderByHash(ctx, rpcHash)
	Require(t, err)
	if fork >= forks.Amsterdam && header.BlockAccessListHash == nil {
		t.Fatal("Typed external L1 header does not contain blockAccessListHash")
	}
	if header.Hash() != rpcHash {
		t.Fatalf("Typed external L1 header hash mismatch: got %s, want %s", header.Hash(), rpcHash)
	}
	if fork >= forks.Amsterdam {
		t.Log("Verified Amsterdam blockAccessListHash and slotNumber fields on the external L1")
	}
}
