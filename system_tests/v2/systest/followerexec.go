// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/triedb"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/execution"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

const (
	// followerExecStartupTimeout bounds the wait for a spawned external exec
	// client to answer eth_chainId.
	followerExecStartupTimeout  = 30 * time.Second
	followerExecShutdownTimeout = 5 * time.Second
	followerExecLogTailBytes    = 16 * 1024
)

// followerExecPool owns the shared external exec client (arb-reth) for the
// worker binary: one spawned process, serialized across tests, reset between them.
type followerExecPool struct {
	mu   sync.Mutex
	proc *followerExecProc
	// abandonedBy names the scenario whose teardown was abandoned while it held
	// the client. Its leaked follower may still write to the client.
	abandonedBy string
}

type followerExecProc struct {
	cmd     *exec.Cmd
	workdir string
	httpURL string
	rpc     *rpc.Client
	log     *os.File
	// spawnedL2msg is the raw init message baked into this instance's genesis.
	spawnedL2msg []byte
}

var followerExecs = &followerExecPool{}

// mustHaveFollowerExecBinary fails fast when the requested external exec
// client binary is missing or not executable.
func mustHaveFollowerExecBinary(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Mode()&0111 == 0 {
		t.Fatalf("systest: can't find arb-reth at %q, did you forget to build it?", path)
	}
}

// acquire hands the shared external exec client to one test (caller holds p.mu),
// resetting it to the test's init message; the returned release runs in the test's cleanup.
func (p *followerExecPool) acquire(t *testing.T, ctx context.Context, binPath string, initMsg *arbostypes.MessageWithMetadata) (*followerExecProc, func()) {
	t.Helper()
	release := func() {
		// A failed test may leave its halted consensus mid-digest; a straggler
		// request landing after the next reset would poison the shared chain.
		if t.Failed() && p.proc != nil {
			t.Logf("systest: external exec client log tail:\n%s", p.proc.logTail())
			p.proc.stop()
			p.proc = nil
		}
	}
	// The genesis bakes in the init message; deploy timing makes its L1 basefee
	// vary across tests, so respawn on a fresh chain spec when it differs.
	if p.proc != nil && !bytes.Equal(p.proc.spawnedL2msg, initMsg.Message.L2msg) {
		p.proc.stop()
		p.proc = nil
	}
	if p.proc == nil {
		proc, err := spawnFollowerExec(t, ctx, binPath, initMsg)
		if err != nil {
			t.Fatalf("systest: %v", err)
		}
		p.proc = proc
	}
	if err := p.proc.reset(ctx, initMsg); err != nil {
		err = fmt.Errorf("%w; log tail:\n%s", err, p.proc.logTail())
		// Retire the instance: a reset that failed leaves it in an unknown state,
		// and every later test would fail the same way on the same process.
		p.proc.stop()
		p.proc = nil
		t.Fatalf("systest: reset external exec client: %v", err)
	}
	return p.proc, release
}

func (p *followerExecPool) shutdown() {
	// Runs after m.Run, when no test should still hold the pool; a leaked lock
	// must leave a stray process behind rather than hang the worker binary.
	if !p.mu.TryLock() {
		log.Print("systest: external exec client still held at shutdown; leaving it running")
		return
	}
	defer p.mu.Unlock()
	// An abandoned teardown's late release writes p.proc without the lock.
	if p.abandonedBy != "" {
		log.Printf("systest: %q's teardown was abandoned; leaving the external exec client running", p.abandonedBy)
		return
	}
	if p.proc == nil {
		return
	}
	p.proc.stop()
	p.proc = nil
}

// spawnFollowerExec starts an arb-reth node on a fresh datadir with a chain spec
// built from initMsg, returning once it answers eth_chainId.
func spawnFollowerExec(t *testing.T, ctx context.Context, binPath string, initMsg *arbostypes.MessageWithMetadata) (*followerExecProc, error) {
	t.Helper()
	parsedInit, err := initMsg.Message.ParseInitMessage()
	if err != nil {
		return nil, fmt.Errorf("parse init message: %w", err)
	}
	workdir, err := os.MkdirTemp("", "systest-follower-exec-")
	if err != nil {
		return nil, fmt.Errorf("workdir: %w", err)
	}
	var rb rollbackGuard
	rb.stage(func() { _ = os.RemoveAll(workdir) })
	defer rb.run()

	chainSpec, err := followerExecChainSpec(t, parsedInit)
	if err != nil {
		return nil, err
	}
	chainPath := filepath.Join(workdir, "chain.json")
	if err := os.WriteFile(chainPath, chainSpec, 0600); err != nil {
		return nil, fmt.Errorf("write chain spec: %w", err)
	}
	// Hold both listeners until every port is picked, so the two don't collide.
	httpListener, err := testhelpers.FreeTCPPortListener()
	if err != nil {
		return nil, fmt.Errorf("http port: %w", err)
	}
	authListener, err := testhelpers.FreeTCPPortListener()
	if err != nil {
		httpListener.Close()
		return nil, fmt.Errorf("authrpc port: %w", err)
	}
	httpPort := testhelpers.AddrTCPPort(httpListener.Addr(), t)
	authPort := testhelpers.AddrTCPPort(authListener.Addr(), t)
	httpListener.Close()
	authListener.Close()

	// #nosec G204 -- binPath comes from the operator's -systest.follower-exec flag.
	cmd := exec.Command(binPath, "node",
		"--chain="+chainPath,
		"--datadir="+filepath.Join(workdir, "db"),
		"--http", "--http.addr=127.0.0.1", fmt.Sprintf("--http.port=%d", httpPort),
		"--http.api=eth,web3,net,debug",
		"--authrpc.addr=127.0.0.1", fmt.Sprintf("--authrpc.port=%d", authPort),
		"--disable-discovery", "--port=0", "--db.exclusive=true", "--ipcdisable")
	logFile, err := os.Create(filepath.Join(workdir, "node.log"))
	if err != nil {
		return nil, fmt.Errorf("node log: %w", err)
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, fmt.Errorf("can't start arb-reth at %s (did you forget to build it?): %w", binPath, err)
	}
	proc := &followerExecProc{cmd: cmd, workdir: workdir, httpURL: fmt.Sprintf("http://127.0.0.1:%d", httpPort), log: logFile, spawnedL2msg: initMsg.Message.L2msg}
	rb.stage(proc.stop)

	if err := proc.awaitReady(ctx); err != nil {
		return nil, err
	}
	rb.commit()
	return proc, nil
}

// followerExecChainSpec rebuilds the harness's L2 genesis from the init message and
// embeds it in the chain-info document expected by arb-reth.
func followerExecChainSpec(t *testing.T, initMsg *arbostypes.ParsedInitMessage) ([]byte, error) {
	chainConfig := initMsg.ChainConfig
	if chainConfig == nil {
		return nil, errors.New("init message carries no chain config")
	}
	serializedChainConfig := initMsg.SerializedChainConfig
	if len(serializedChainConfig) == 0 {
		var err error
		serializedChainConfig, err = json.Marshal(chainConfig)
		if err != nil {
			return nil, fmt.Errorf("marshal chain config: %w", err)
		}
	}
	if !json.Valid(serializedChainConfig) {
		return nil, errors.New("init message carries invalid serialized chain config")
	}
	info := arbtest.NewArbTestInfo(t, chainConfig.ChainID)

	sdb := state.NewDatabase(triedb.NewDatabase(rawdb.NewMemoryDatabase(), &triedb.Config{Preimages: true}), nil)
	statedb, err := state.New(types.EmptyRootHash, sdb)
	if err != nil {
		return nil, fmt.Errorf("empty state: %w", err)
	}
	// Mirrors arbosState.InitializeArbosInDatabase for the harness's simple init
	// data: ArbOS state plus plain accounts (no retryables, no address table).
	if _, err := arbosState.InitializeArbosState(statedb, burn.NewSystemBurner(nil, false), chainConfig, nil, initMsg); err != nil {
		return nil, fmt.Errorf("initialize ArbOS state: %w", err)
	}
	for _, account := range info.ArbInitData.Accounts {
		if account.ContractInfo != nil || account.AggregatorInfo != nil {
			return nil, fmt.Errorf("account %s: only plain accounts supported in the follower chain spec", account.Addr)
		}
		statedb.SetBalance(account.Addr, uint256.MustFromBig(account.EthBalance), tracing.BalanceChangeUnspecified)
		statedb.SetNonce(account.Addr, account.Nonce, tracing.NonceChangeUnspecified)
	}
	genesisBlockNum := chainConfig.ArbitrumChainParams.GenesisBlockNum
	rules := chainConfig.Rules(new(big.Int).SetUint64(genesisBlockNum), false, 0, chainConfig.ArbitrumChainParams.InitialArbOSVersion)
	root, err := statedb.Commit(rules, genesisBlockNum)
	if err != nil {
		return nil, fmt.Errorf("commit genesis state: %w", err)
	}
	statedb, err = state.New(root, sdb)
	if err != nil {
		return nil, fmt.Errorf("reopen genesis state: %w", err)
	}

	alloc := types.GenesisAlloc{}
	for _, acct := range statedb.RawDump(&state.DumpConfig{}).Accounts {
		if acct.Address == nil {
			return nil, fmt.Errorf("genesis account %x has no address preimage", acct.AddressHash)
		}
		balance, ok := new(big.Int).SetString(acct.Balance, 10)
		if !ok {
			return nil, fmt.Errorf("bad balance %q for %s", acct.Balance, acct.Address)
		}
		ga := types.Account{Balance: balance, Nonce: acct.Nonce, Code: acct.Code}
		if len(acct.Storage) > 0 {
			ga.Storage = make(map[common.Hash]common.Hash, len(acct.Storage))
			for k, v := range acct.Storage {
				ga.Storage[k] = common.HexToHash(v)
			}
		}
		alloc[*acct.Address] = ga
	}

	// Header values mirror the harness genesis; the exec client force-overrides
	// them anyway when config.arbitrum.InitialArbOSVersion is set.
	gen := &core.Genesis{
		Alloc:                 alloc,
		Nonce:                 1,
		Difficulty:            big.NewInt(1),
		GasLimit:              l2pricing.GethBlockGasLimit,
		BaseFee:               big.NewInt(l2pricing.InitialBaseFeeWei),
		SerializedChainConfig: string(serializedChainConfig),
	}
	initialL1BaseFee := initMsg.InitialL1BaseFee
	if initialL1BaseFee == nil {
		initialL1BaseFee = arbostypes.DefaultInitialL1BaseFee
	}
	gen.ArbOSInit = &params.ArbOSInit{InitialL1BaseFee: initialL1BaseFee}
	genesisJSON, err := gen.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("marshal Nitro genesis: %w", err)
	}
	chainInfoJSON, err := json.Marshal(map[string]json.RawMessage{
		"chain-config": serializedChainConfig,
		"genesis":      genesisJSON,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal chain info: %w", err)
	}
	return chainInfoJSON, nil
}

// awaitReady polls until the node answers eth_chainId, keeping the connection.
func (p *followerExecProc) awaitReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, followerExecStartupTimeout)
	defer cancel()
	client, err := rpc.DialContext(ctx, p.httpURL)
	if err != nil {
		return err
	}
	p.rpc = client
	var lastErr error
	werr := waitFor(ctx, "external exec client to answer eth_chainId", func() bool {
		var id string
		lastErr = p.rpc.CallContext(ctx, &id, "eth_chainId")
		return lastErr == nil
	})
	if werr == nil {
		return nil
	}
	if lastErr != nil {
		werr = fmt.Errorf("%w (last error: %w)", werr, lastErr)
	}
	return fmt.Errorf("%w; log tail:\n%s", werr, p.logTail())
}

func (p *followerExecProc) logTail() string {
	data, err := os.ReadFile(p.log.Name())
	if err != nil {
		return "systest: read node.log: " + err.Error()
	}
	if len(data) > followerExecLogTailBytes {
		data = data[len(data)-followerExecLogTailBytes:]
	}
	return string(data)
}

// reset rolls the shared chain back to genesis and re-delivers the init message:
// the exec client consumes its cached init at block 1, and consensus digests from message 1.
func (p *followerExecProc) reset(ctx context.Context, initMsg *arbostypes.MessageWithMetadata) error {
	none := []arbostypes.MessageWithMetadataAndBlockInfo{}
	if err := p.rpc.CallContext(ctx, nil, execution.RPCNamespace+"_reorg", 1, none, none); err != nil {
		return fmt.Errorf("reorg to genesis: %w", err)
	}
	var res execution.MessageResult
	if err := p.rpc.CallContext(ctx, &res, execution.RPCNamespace+"_digestMessage", 0, initMsg, nil); err != nil {
		return fmt.Errorf("re-deliver init message: %w", err)
	}
	// Assert the canonical chain really rewound, so cross-test residue fails
	// here and not as a confusing parity mismatch mid-test.
	block, err := ethclient.NewClient(p.rpc).BlockNumber(ctx)
	if err != nil {
		return fmt.Errorf("block number: %w", err)
	}
	if block != 0 {
		return fmt.Errorf("canonical head at block %d after reset, want 0", block)
	}
	return nil
}

// followerRPCClient guards the scenario-facing RPC connection to the external
// exec client, rejecting calls the follower cannot serve honestly (see followerCallAllowed).
type followerRPCClient struct {
	inner *rpc.Client
}

func (c *followerRPCClient) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if err := followerCallAllowed(method, args); err != nil {
		return err
	}
	return c.inner.CallContext(ctx, result, method, args...)
}

func (c *followerRPCClient) BatchCallContext(ctx context.Context, b []rpc.BatchElem) error {
	for _, elem := range b {
		if err := followerCallAllowed(elem.Method, elem.Args); err != nil {
			return err
		}
	}
	return c.inner.BatchCallContext(ctx, b)
}

func (c *followerRPCClient) EthSubscribe(ctx context.Context, channel any, args ...any) (*rpc.ClientSubscription, error) {
	return c.inner.EthSubscribe(ctx, channel, args...)
}

func (c *followerRPCClient) Close() { c.inner.Close() }

// followerCallAllowed rejects sends (the follower must never sequence) and
// finality-tag reads (stale across shared-instance resets).
func followerCallAllowed(method string, args []any) error {
	if strings.HasPrefix(method, "eth_sendRawTransaction") {
		return errors.New("systest: the external follower is read-only; send transactions to the sequencer (env.L2)")
	}
	for _, arg := range args {
		if filter, ok := arg.(map[string]any); ok {
			if err := followerCallAllowed(method, []any{filter["fromBlock"], filter["toBlock"]}); err != nil {
				return err
			}
			continue
		}
		if bnh, ok := arg.(rpc.BlockNumberOrHash); ok && bnh.BlockNumber != nil {
			arg = bnh.BlockNumber.String()
		}
		if tag, ok := arg.(string); ok && (tag == "safe" || tag == "finalized") {
			return fmt.Errorf("systest: %s %q is unreliable on the external follower across resets; use an explicit block number or the sequencer", method, tag)
		}
	}
	return nil
}

// dialClient dials the exec client's public endpoint, wrapped in the follower guard.
func (p *followerExecProc) dialClient(ctx context.Context) (*ethclient.Client, error) {
	inner, err := rpc.DialContext(ctx, p.httpURL)
	if err != nil {
		return nil, err
	}
	return ethclient.NewClient(&followerRPCClient{inner: inner}), nil
}

func (p *followerExecProc) stop() {
	if p.rpc != nil {
		p.rpc.Close()
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	exited := make(chan error, 1)
	go func() { exited <- p.cmd.Wait() }()
	select {
	case err := <-exited:
		if err != nil {
			log.Printf("systest: external exec client exit: %v", err)
		}
	case <-time.After(followerExecShutdownTimeout): //nolint:forbidigo // grace period before the kill
		log.Print("systest: external exec client ignored SIGTERM; killing it")
		_ = p.cmd.Process.Kill()
		<-exited
	}
	p.log.Close()
	_ = os.RemoveAll(p.workdir)
}

// followerExecEligible returns why params may not attach an external exec follower:
// anything the test does that changes the genesis (or needs geth follower internals)
// is out. A -systest.arbos pin stays eligible since it applies to the follower as well.
func (b *builder) followerExecEligible(sp scheduleParams) string {
	switch {
	case b.topology() == TopologyL2Only:
		return "L2-only scenarios assume no parent chain"
	case b.topology() == TopologyStakingValidation:
		return "staking-validation follower runs a staker; external exec clients lack the recorder API"
	case b.arbOS.IsSome():
		return "pinned ArbOS version changes the genesis"
	case len(b.dims[axisArbOS]) > 0 || len(sp.MatrixArbOS) > 0:
		return "ArbOS matrix changes the genesis"
	case b.arbOSInit != nil:
		return "custom ArbOS init changes the genesis"
	case len(b.initDataOverrides) > 0:
		return "init data override changes the genesis"
	case len(b.chainConfigOverrides) > 0:
		return "chain config override changes the genesis"
	case len(b.dims[axisDA]) > 0:
		return "DA matrix can change the genesis"
	case len(b.followers) > 1 || slices.ContainsFunc(b.followers, nodeSpec.customized):
		return "configured or extra followers run in-process"
	case b.skipExternalFollower:
		return "the scenario needs an in-process follower"
	}
	return ""
}

// applyFollowerExec attaches an external exec follower to an eligible builder;
// ineligible tests run unchanged. The post-hook waits for the follower to sync.
func applyFollowerExec(b *builder, sp scheduleParams) {
	if sp.FollowerExec == "" {
		return
	}
	if reason := b.followerExecEligible(sp); reason != "" {
		log.Printf("systest: external follower skipped for %q: %s", b.name, reason)
		return
	}
	b.followerExec = sp.FollowerExec
	if len(b.followers) == 0 {
		b.followers = append(b.followers, nodeSpec{})
	}
	b.postHooks = append(b.postHooks, (*Env).waitFollowersSynced)
}
