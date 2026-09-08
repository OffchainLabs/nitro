// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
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
}

type followerExecProc struct {
	cmd     *exec.Cmd
	workdir string
	httpURL string
	rpc     *rpc.Client
	log     *os.File
	// spawnedInit is the parsed init message baked into this instance's genesis.
	spawnedInit *arbostypes.ParsedInitMessage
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

// acquire locks the shared external exec client for one test, spawning it on
// first use and resetting it to genesis with the test's init message. The
// returned release must run in the test's cleanup.
func (p *followerExecPool) acquire(t *testing.T, ctx context.Context, binPath string, initMsg *arbostypes.MessageWithMetadata) (*followerExecProc, func()) {
	t.Helper()
	p.mu.Lock()
	release := func() {
		// A failed test may leave its halted consensus mid-digest; a straggler
		// request landing after the next reset would poison the shared chain.
		if t.Failed() && p.proc != nil {
			t.Logf("systest: external exec client log tail:\n%s", p.proc.logTail())
			p.proc.stop()
			p.proc = nil
		}
		p.mu.Unlock()
	}
	parsedInit, err := initMsg.Message.ParseInitMessage()
	if err != nil {
		release()
		t.Fatalf("systest: parse init message: %v", err)
	}
	// The genesis bakes in the init message; deploy timing makes its L1 basefee
	// vary across tests, so respawn on a fresh chain spec when it differs.
	if p.proc != nil && !sameInitMessage(p.proc.spawnedInit, parsedInit) {
		p.proc.stop()
		p.proc = nil
	}
	if p.proc == nil {
		proc, err := spawnFollowerExec(t, ctx, binPath, parsedInit)
		if err != nil {
			release()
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
		release()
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
	if p.proc == nil {
		return
	}
	p.proc.stop()
	p.proc = nil
}

// spawnFollowerExec starts an arb-reth node on a fresh datadir with the shared
// dev-chain spec, returning once it answers eth_chainId.
func spawnFollowerExec(t *testing.T, ctx context.Context, binPath string, initMsg *arbostypes.ParsedInitMessage) (*followerExecProc, error) {
	t.Helper()
	workdir, err := os.MkdirTemp("", "systest-follower-exec-")
	if err != nil {
		return nil, fmt.Errorf("workdir: %w", err)
	}
	var rb rollbackGuard
	rb.stage(func() { _ = os.RemoveAll(workdir) })
	defer rb.run()

	chainSpec, err := followerExecChainSpec(t, initMsg)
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
	proc := &followerExecProc{cmd: cmd, workdir: workdir, httpURL: fmt.Sprintf("http://127.0.0.1:%d", httpPort), log: logFile, spawnedInit: initMsg}
	rb.stage(proc.stop)

	if err := proc.awaitReady(ctx); err != nil {
		return nil, err
	}
	rb.commit()
	return proc, nil
}

// followerExecChainSpec builds the geth-genesis chain spec the external exec
// client boots from. It must reproduce the harness's L2 genesis exactly, so it
// rebuilds that genesis state from the real init message on a preimage-recording
// trie (the regular genesis writer keeps none) and dumps it into the alloc.
func followerExecChainSpec(t *testing.T, initMsg *arbostypes.ParsedInitMessage) ([]byte, error) {
	chainConfig := chainConfigForSpec(Spec{})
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
	root, err := statedb.Commit(chainConfig.ArbitrumChainParams.GenesisBlockNum, true, false)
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
		Config:     chainConfig,
		Alloc:      alloc,
		Nonce:      1,
		Difficulty: big.NewInt(1),
		GasLimit:   l2pricing.GethBlockGasLimit,
		BaseFee:    big.NewInt(l2pricing.InitialBaseFeeWei),
	}
	out, err := gen.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("marshal chain spec: %w", err)
	}
	return out, nil
}

// awaitReady polls until the node answers eth_chainId, keeping the connection.
func (p *followerExecProc) awaitReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, followerExecStartupTimeout)
	defer cancel()
	var lastErr error
	werr := waitFor(ctx, "external exec client to answer eth_chainId", func() bool {
		client, err := rpc.DialContext(ctx, p.httpURL)
		if err == nil {
			var id string
			if err = client.CallContext(ctx, &id, "eth_chainId"); err == nil {
				p.rpc = client
				return true
			}
			client.Close()
		}
		lastErr = err
		return false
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

// reset rolls the shared chain back to genesis and re-delivers the test's init
// message: the exec client consumes its cached init at block 1, and consensus
// digests from message 1, so message 0 must come from the harness.
func (p *followerExecProc) reset(ctx context.Context, initMsg *arbostypes.MessageWithMetadata) error {
	none := []arbostypes.MessageWithMetadataAndBlockInfo{}
	if err := p.rpc.CallContext(ctx, nil, execution.RPCNamespace+"_reorg", 1, none, none); err != nil {
		return fmt.Errorf("reorg to genesis: %w", err)
	}
	var res execution.MessageResult
	if err := p.rpc.CallContext(ctx, &res, execution.RPCNamespace+"_digestMessage", 0, initMsg, nil); err != nil {
		return fmt.Errorf("re-deliver init message: %w", err)
	}
	var head uint64
	if err := p.rpc.CallContext(ctx, &head, execution.RPCNamespace+"_headMessageIndex"); err != nil {
		return fmt.Errorf("head message index: %w", err)
	}
	if head != 0 {
		return fmt.Errorf("head at %d after reset, want 0", head)
	}
	// The head index above is the producer's counter; also assert the canonical
	// chain really rewound, so cross-test residue fails here and not as a
	// confusing parity mismatch mid-test.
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

// followerCallAllowed rejects sends (the follower must never sequence; the geth
// follower fails these loudly via ForwardingTarget "null") and finality-tag
// reads (stale across shared-instance resets until consensus pushes fresh data).
func followerCallAllowed(method string, args []any) error {
	if method == "eth_sendRawTransaction" {
		return errors.New("systest: the external follower is read-only; send transactions to the sequencer (env.L2)")
	}
	for _, arg := range args {
		if filter, ok := arg.(map[string]any); ok {
			if err := followerCallAllowed(method, []any{filter["fromBlock"], filter["toBlock"]}); err != nil {
				return err
			}
			continue
		}
		if tag, ok := arg.(string); ok && (tag == "safe" || tag == "finalized") {
			return fmt.Errorf("systest: %s %q is unreliable on the external follower across resets; use an explicit block number or the sequencer", method, tag)
		}
	}
	return nil
}

// sameInitMessage reports whether two parsed init messages produce the same genesis.
func sameInitMessage(a, b *arbostypes.ParsedInitMessage) bool {
	return a.ChainId.Cmp(b.ChainId) == 0 &&
		a.InitialL1BaseFee.Cmp(b.InitialL1BaseFee) == 0 &&
		bytes.Equal(a.SerializedChainConfig, b.SerializedChainConfig)
}

// dialClient dials the exec client's public endpoint, wrapped in the follower guard.
func (p *followerExecProc) dialClient(ctx context.Context) (*ethclient.Client, error) {
	inner, err := rpc.DialContext(ctx, p.httpURL)
	if err != nil {
		return nil, err
	}
	return ethclient.NewClient(&followerRPCClient{inner: inner}), nil
}

// genesisHash returns the exec client's block-0 hash.
func (p *followerExecProc) genesisHash(ctx context.Context) (common.Hash, error) {
	header, err := ethclient.NewClient(p.rpc).HeaderByNumber(ctx, common.Big0)
	if err != nil {
		return common.Hash{}, err
	}
	return header.Hash(), nil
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
	case <-time.After(followerExecShutdownTimeout):
		log.Print("systest: external exec client ignored SIGTERM; killing it")
		_ = p.cmd.Process.Kill()
		<-exited
	}
	p.log.Close()
	_ = os.RemoveAll(p.workdir)
}

// followerExecEligible reports whether params may attach an external exec
// follower: the shared instance runs one fixed chain spec, so anything that
// changes the genesis (or needs geth follower internals) is out.
func (b *builder) followerExecEligible(sp scheduleParams) (bool, string) {
	switch {
	case b.topology == TopologyL2Only:
		return false, "L2-only scenarios assume no parent chain"
	case b.topology == TopologyStakingValidation:
		return false, "full-stack follower runs a staker; external exec clients lack the recorder API"
	case b.arbOS.IsSome() || sp.ArbOS.IsSome():
		return false, "pinned ArbOS version changes the genesis"
	case len(b.dims[axisArbOS]) > 0 || len(sp.MatrixArbOS) > 0:
		return false, "ArbOS matrix changes the genesis"
	case b.arbOSInit != nil:
		return false, "custom ArbOS init changes the genesis"
	case len(b.initDataOverrides) > 0:
		return false, "init data override changes the genesis"
	case len(b.chainConfigOverrides) > 0:
		return false, "chain config override changes the genesis"
	case len(b.followerExecOverrides) > 0:
		return false, "follower exec-config overrides only apply to the in-process geth follower"
	}
	return true, ""
}

// applyFollowerExec attaches an external exec follower to an eligible builder;
// ineligible tests run unchanged. The post-hook waits for the follower to digest
// the sequencer's stream; consensus enforces block-hash parity per message via the feed.
func applyFollowerExec(b *builder, sp scheduleParams) {
	if sp.FollowerExec == "" {
		return
	}
	ok, reason := b.followerExecEligible(sp)
	if !ok {
		log.Printf("systest: external follower skipped for %q: %s", b.name, reason)
		return
	}
	b.followerExec = sp.FollowerExec
	if b.topology == TopologyL1L2 {
		b.topology = TopologyMultiNode
	}
	b.postHooks = append(b.postHooks, (*Env).waitFollowersSynced)
}
