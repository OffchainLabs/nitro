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
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethclient/gethclient"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/triedb"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/execution"
	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

const (
	followerExecShutdownTimeout = 5 * time.Second
	followerExecLogTailBytes    = 16 * 1024
	// arbRethMaxArbOS is the newest ArbOS that arb-reth starts at. Keep it equal to
	// `MAX_ARBOS_VERSION_SUPPORTED` in crates/chainspec/src/lib.rs.
	arbRethMaxArbOS = params.ArbosVersion_61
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
	cmd *exec.Cmd
	// exited closes when cmd.Wait returns. Read exitErr and cmd.ProcessState only after that.
	exited  chan struct{}
	exitErr error
	workdir string
	httpURL string
	wsURL   string
	rpc     *rpc.Client
	log     *os.File
	// chainSpec is the chain-info document this instance's genesis was built from.
	chainSpec []byte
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
// initData and arbOSInit must be the ones the sequencer's genesis was built from.
func (p *followerExecPool) acquire(t *testing.T, ctx context.Context, binPath string, initMsg *arbostypes.MessageWithMetadata, initData *statetransfer.ArbosInitializationInfo, arbOSInit *params.ArbOSInit) (*followerExecProc, func()) {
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
	parsedInit, err := initMsg.Message.ParseInitMessage()
	if err != nil {
		t.Fatalf("systest: parse init message: %v", err)
	}
	chainSpec, err := followerExecChainSpec(parsedInit, initData, arbOSInit)
	if err != nil {
		t.Fatalf("systest: %v", err)
	}
	// A reset keeps the genesis, which differs across tests in the init message's
	// L1 basefee (deploy timing) and in the allocation (genesis options).
	if p.proc != nil && !bytes.Equal(p.proc.chainSpec, chainSpec) {
		p.proc.stop()
		p.proc = nil
	}
	if p.proc == nil {
		proc, err := spawnFollowerExec(t, ctx, binPath, chainSpec)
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

// spawnFollowerExec starts an arb-reth node on a fresh datadir with chainSpec,
// returning once it answers eth_chainId.
func spawnFollowerExec(t *testing.T, ctx context.Context, binPath string, chainSpec []byte) (*followerExecProc, error) {
	t.Helper()
	workdir, err := os.MkdirTemp("", "systest-follower-exec-")
	if err != nil {
		return nil, fmt.Errorf("workdir: %w", err)
	}
	var rb rollbackGuard
	rb.stage(func() { _ = os.RemoveAll(workdir) })
	defer rb.run()

	chainPath := filepath.Join(workdir, "chain.json")
	if err := os.WriteFile(chainPath, chainSpec, 0600); err != nil {
		return nil, fmt.Errorf("write chain spec: %w", err)
	}
	// Hold the listeners until every port is picked, so none collide.
	httpListener, err := testhelpers.FreeTCPPortListener()
	if err != nil {
		return nil, fmt.Errorf("http port: %w", err)
	}
	authListener, err := testhelpers.FreeTCPPortListener()
	if err != nil {
		httpListener.Close()
		return nil, fmt.Errorf("authrpc port: %w", err)
	}
	wsListener, err := testhelpers.FreeTCPPortListener()
	if err != nil {
		httpListener.Close()
		authListener.Close()
		return nil, fmt.Errorf("ws port: %w", err)
	}
	httpPort := testhelpers.AddrTCPPort(httpListener.Addr(), t)
	authPort := testhelpers.AddrTCPPort(authListener.Addr(), t)
	wsPort := testhelpers.AddrTCPPort(wsListener.Addr(), t)
	httpListener.Close()
	authListener.Close()
	wsListener.Close()

	// #nosec G204 -- binPath comes from the operator's -systest.follower-exec flag.
	cmd := exec.Command(binPath, "node",
		"--chain="+chainPath,
		"--datadir="+filepath.Join(workdir, "db"),
		"--http", "--http.addr=127.0.0.1", fmt.Sprintf("--http.port=%d", httpPort),
		"--http.api=eth,web3,net,debug",
		"--ws", "--ws.addr=127.0.0.1", fmt.Sprintf("--ws.port=%d", wsPort),
		"--ws.api=eth,web3,net,debug",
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
	proc := &followerExecProc{cmd: cmd, exited: make(chan struct{}), workdir: workdir, httpURL: fmt.Sprintf("http://127.0.0.1:%d", httpPort), wsURL: fmt.Sprintf("ws://127.0.0.1:%d", wsPort), log: logFile, chainSpec: chainSpec}
	go func() {
		proc.exitErr = cmd.Wait()
		close(proc.exited)
	}()
	rb.stage(proc.stop)

	if err := proc.awaitReady(ctx); err != nil {
		return nil, err
	}
	rb.commit()
	return proc, nil
}

// followerExecChainSpec rebuilds the sequencer's L2 genesis from its init message, init
// data, and ArbOS init, and embeds it in the chain-info document expected by arb-reth.
func followerExecChainSpec(initMsg *arbostypes.ParsedInitMessage, initData *statetransfer.ArbosInitializationInfo, arbOSInit *params.ArbOSInit) ([]byte, error) {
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
	if len(initData.RetryableData) > 0 {
		return nil, errors.New("the follower chain spec supports no genesis retryables")
	}

	sdb := state.NewDatabase(triedb.NewDatabase(rawdb.NewMemoryDatabase(), &triedb.Config{Preimages: true}), nil)
	statedb, err := state.New(types.EmptyRootHash, sdb)
	if err != nil {
		return nil, fmt.Errorf("empty state: %w", err)
	}
	// Mirrors arbosState.InitializeArbosInDatabase, which can't be called here
	// because it turns off the preimages the dump below needs for addresses.
	arbos, err := arbosState.InitializeArbosState(statedb, burn.NewSystemBurner(nil, false), chainConfig, arbOSInit, initMsg)
	if err != nil {
		return nil, fmt.Errorf("initialize ArbOS state: %w", err)
	}
	if initData.ChainOwner != (common.Address{}) {
		if err := arbos.ChainOwners().Add(initData.ChainOwner); err != nil {
			return nil, fmt.Errorf("add chain owner: %w", err)
		}
	}
	for _, addr := range initData.AddressTableContents {
		if _, err := arbos.AddressTable().Register(addr); err != nil {
			return nil, fmt.Errorf("register address table entry %s: %w", addr, err)
		}
	}
	for _, account := range initData.Accounts {
		if account.AggregatorInfo != nil {
			return nil, fmt.Errorf("account %s: the follower chain spec supports no aggregator accounts", account.Addr)
		}
		statedb.SetBalance(account.Addr, uint256.MustFromBig(account.EthBalance), tracing.BalanceChangeUnspecified)
		statedb.SetNonce(account.Addr, account.Nonce, tracing.NonceChangeUnspecified)
		if account.ContractInfo != nil {
			statedb.SetCode(account.Addr, account.ContractInfo.Code, tracing.CodeChangeUnspecified)
			for k, v := range account.ContractInfo.ContractStorage {
				statedb.SetState(account.Addr, k, v)
			}
		}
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
	// arb-reth reruns ArbOS initialization from this before applying the alloc.
	var genesisArbOSInit params.ArbOSInit
	if arbOSInit != nil {
		genesisArbOSInit = *arbOSInit
	}
	genesisArbOSInit.InitialL1BaseFee = initialL1BaseFee
	gen.ArbOSInit = &genesisArbOSInit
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
	client, err := rpc.DialContext(ctx, p.httpURL)
	if err != nil {
		return err
	}
	p.rpc = client
	var lastErr error
	werr := waitFor(ctx, "external exec client to answer eth_chainId", func() bool {
		if p.hasExited() {
			return true
		}
		var id string
		lastErr = p.rpc.CallContext(ctx, &id, "eth_chainId")
		return lastErr == nil
	})
	if p.hasExited() {
		return fmt.Errorf("external exec client exited before answering eth_chainId (%s); log tail:\n%s", p.cmd.ProcessState, p.logTail())
	}
	if werr == nil {
		return nil
	}
	if lastErr != nil {
		werr = fmt.Errorf("%w (last error: %w)", werr, lastErr)
	}
	return fmt.Errorf("%w; log tail:\n%s", werr, p.logTail())
}

func (p *followerExecProc) hasExited() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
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
	return checkTrieRootIsGenesis(ctx, p.rpc)
}

// checkTrieRootIsGenesis catches leftover state that the head check in `reset` can't see, such as
// an account left in arb-reth's trie after a reorg has put the head back at block 0.
func checkTrieRootIsGenesis(ctx context.Context, client *rpc.Client) error {
	genesis, err := ethclient.NewClient(client).HeaderByNumber(ctx, common.Big0)
	if err != nil {
		return fmt.Errorf("genesis header: %w", err)
	}
	proof, err := gethclient.New(client).GetProof(ctx, common.Address{}, nil, nil)
	if err != nil {
		return fmt.Errorf("state proof: %w", err)
	}
	if len(proof.AccountProof) == 0 {
		return errors.New("state proof has no trie nodes")
	}
	rootNode, err := hexutil.Decode(proof.AccountProof[0])
	if err != nil {
		return fmt.Errorf("state proof root node: %w", err)
	}
	if root := crypto.Keccak256Hash(rootNode); root != genesis.Root {
		return fmt.Errorf("state trie root %s after reset, want genesis root %s", root, genesis.Root)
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
// It dials over WS, because the harness's waits subscribe to new heads.
func (p *followerExecProc) dialClient(ctx context.Context) (*ethclient.Client, error) {
	inner, err := rpc.DialContext(ctx, p.wsURL)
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
	select {
	case <-p.exited:
		if p.exitErr != nil {
			log.Printf("systest: external exec client exit: %v", p.exitErr)
		}
	case <-time.After(followerExecShutdownTimeout): //nolint:forbidigo // grace period before the kill
		log.Print("systest: external exec client ignored SIGTERM; killing it")
		_ = p.cmd.Process.Kill()
		<-p.exited
	}
	p.log.Close()
	_ = os.RemoveAll(p.workdir)
}

// execClient is the execution client that a matrix cell runs its follower on.
type execClient string

const (
	execClientGeth execClient = "geth"
	execClientReth execClient = "reth"
)

func (c execClient) Valid() bool { return c == execClientGeth || c == execClientReth }

// followerExecEligible returns why the test can't run its follower on arb-reth, or "".
// Genesis options don't count, because the follower's genesis is built from the sequencer's.
func (b *builder) followerExecEligible() string {
	switch {
	case b.skipExternalFollower:
		return "the test needs an in-process follower"
	case slices.ContainsFunc(b.followers, nodeSpec.needsInProcessExec):
		return "a follower has a role arb-reth can't serve"
	}
	return ""
}

// needsInProcessExec reports whether the node has a role that only the in-process geth client
// serves. It starts from `customized`, so a role added later keeps the test off arb-reth by default.
func (s nodeSpec) needsInProcessExec() bool {
	s.config, s.execClientOnly, s.parentChainOnly = nil, false, false
	return s.customized()
}

// isExternalFollower reports whether follower `i` runs on arb-reth. The test binary shares one
// arb-reth process, so only the first follower does, and the others run on in-process geth.
func isExternalFollower(spec Spec, i int) bool {
	return spec.FollowerExec != "" && i == 0
}

func externalFollowerReadsFeed(spec Spec, followers []nodeSpec) bool {
	return spec.FollowerExec != "" && (len(followers) == 0 || !followers[0].parentChainOnly)
}

func anyParentChainOnly(followers []nodeSpec) bool {
	return slices.ContainsFunc(followers, func(f nodeSpec) bool { return f.parentChainOnly })
}

// useExecClient moves an eligible reth cell's follower to arb-reth and caps the cell at the newest
// ArbOS that arb-reth supports. A cell that `followerExecEligible` rejects skips with that reason.
func (b *builder) useExecClient(c execClient, rethPath string) {
	b.execClient = c
	if c != execClientReth {
		return
	}
	if b.rethSkip = b.followerExecEligible(); b.rethSkip != "" {
		return
	}
	b.followerExec = rethPath
	if len(b.followers) == 0 {
		b.followers = append(b.followers, nodeSpec{})
	}
	if b.maxArbOS == 0 || b.maxArbOS > arbRethMaxArbOS {
		b.maxArbOS = arbRethMaxArbOS
	}
}
