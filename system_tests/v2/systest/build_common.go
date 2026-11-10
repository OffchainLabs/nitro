// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/johannesboyne/gofakes3"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	// debug_trace* finds a named tracer only if its package is imported.
	_ "github.com/ethereum/go-ethereum/eth/tracers/js"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbnode/parent"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/cmd/conf"
	nitroinit "github.com/offchainlabs/nitro/cmd/nitro/init"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/execution/gethexec"
	_ "github.com/offchainlabs/nitro/execution/nodeinterface"
	"github.com/offchainlabs/nitro/execution_consensus"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	"github.com/offchainlabs/nitro/statetransfer"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/signature"
	"github.com/offchainlabs/nitro/util/testhelpers"
	"github.com/offchainlabs/nitro/util/testhelpers/env"
	testflag "github.com/offchainlabs/nitro/util/testhelpers/flag"
	"github.com/offchainlabs/nitro/validator/server_common"
	"github.com/offchainlabs/nitro/wsbroadcastserver"
)

// overrides bundles the mutators and node specs carried schedule→buildNode. Each
// slice runs in registration order.
type overrides struct {
	NodeConfig     []func(*NodeConfig, *Env)
	Sequencer      nodeSpec
	InitData       []func(*arbtest.BlockchainTestInfo)
	ChainConfig    []func(*params.ChainConfig)
	RollupConfig   []func(*rollupgen.Config)
	L3RollupConfig []func(*rollupgen.Config)
	Followers      []nodeSpec
	L3Followers    []nodeSpec
	preBuilds      []preBuilder
	coordinator    *coordinatorSpec
}

// buildNode builds the run's nodes into `e` and returns a cleanup that the runner owns.
func buildNode(t *testing.T, ctx context.Context, e *Env, o overrides) func() {
	t.Helper()
	r := &buildRun{t: t, ctx: ctx, e: e, o: o, chainConfig: chainConfigFor(t, e.Spec, o)}
	return runPlan(r, planFor(e.Spec, o))
}

// prepareL2 creates the L2 accounts, then starts the pre-builds, which read them.
func prepareL2(r *buildRun) {
	r.t.Helper()
	r.l2Info = newL2Info(r.t, r.chainConfig, r.o.InitData)
	r.e.startPreBuilds(r.ctx, r.o.preBuilds, r.l2Info)
}

// buildSequencer starts `env.L2`, wired to the parent chain when the run has one.
func buildSequencer(r *buildRun) {
	t, ctx, e := r.t, r.ctx, r.e
	t.Helper()
	spec := e.Spec

	newBase := arbnode.ConfigDefaultL2Test
	var rollup *chaininfo.RollupAddresses
	if r.l1 != nil {
		newBase, rollup = arbnode.ConfigDefaultL1Test, e.L1.rollup
	}
	cfg, addressFilter := configureSequencer(t, e, spec, r.o, newBase(), rollup)
	boot := &nodeBoot{
		t: t, ctx: ctx, chainCfg: r.chainConfig, arbOSInit: spec.arbOSInit, initData: r.l2Info.ArbInitData,
		pins: sequencerPins(spec, r.o),
	}
	boot.setConfig(cfg)
	if r.l1 == nil {
		boot.wasmRoot = moduleRootFor(t, spec)
	} else {
		// v1's `BuildL1` sets this too. The batch poster's gas-delta probe is
		// unreliable on Amsterdam.
		if r.l1.fork >= forks.Amsterdam && cfg.Node.BatchPoster.ParentChainEip7623 == "auto" {
			cfg.Node.BatchPoster.ParentChainEip7623 = "yes"
		}
		boot.initMsg, boot.l1Client, boot.blobReader, boot.wasmRoot = r.initMsg, r.l1.client, r.l1.blobReader, r.wasmRoot
		boot.posterTxOpts, boot.dataSigner = sequencerCredentials(ctx, r.l1.info)
		if r.o.Sequencer.stakes {
			boot.validatorTxOpts = stakerTxOpts(ctx, r.l1.info, 0)
		}
	}
	h := &L2Handle{ChainHandle: ChainHandle{Info: r.l2Info, e: e, name: "l2"}, addressFilter: addressFilter, boot: boot}
	if r.o.Sequencer.parentChainFaults {
		h.boot.injectParentChainFaults()
	}
	bootNode(h)
	r.onStop(h.stopNode)
	if r.o.coordinator != nil {
		e.WaitForChosenSequencer(h)
	}
	becomeChainOwner(t, ctx, spec, r.chainConfig, h.Client, h.Info)
	e.L2 = h
}

// nodeBoot is everything bootNode needs to start an L2 node, kept on the handle
// so the node can start again on the same data directory.
type nodeBoot struct {
	t   *testing.T
	ctx context.Context

	nodeCfg   *arbnode.Config
	execCfg   *gethexec.Config
	stackCfg  *node.Config
	chainCfg  *params.ChainConfig
	arbOSInit *params.ArbOSInit
	// initData is the genesis allocation as first built, which a later
	// GenerateGenesisAccount on the handle's Info must not change.
	initData statetransfer.ArbosInitializationInfo

	// initMsg and l1Client are nil on an L2-only node.
	initMsg  *arbostypes.ParsedInitMessage
	l1Client *ethclient.Client

	addresses       *chaininfo.RollupAddresses
	validatorTxOpts *bind.TransactOpts
	posterTxOpts    *bind.TransactOpts
	dataSigner      signature.DataSignerFunc
	blobReader      containers.Option[daprovider.BlobReader]
	wasmRoot        common.Hash
	execClientOnly  bool
	// faults is nil unless the node declared ParentChainFaults.
	faults *ParentChainFaultInjector
	// fatals is nil unless the node declared `ExpectsFatal`.
	fatals *expectedFatals

	trieNoAsyncFlush    bool
	noHistoryIndexDelay bool

	pins []pin
}

// config returns b's config without copying it. A change through its pointers
// reaches the next boot, and setConfig stores a field the caller replaced.
func (b *nodeBoot) config() *NodeConfig {
	return &NodeConfig{Node: b.nodeCfg, Exec: b.execCfg, Stack: b.stackCfg, Rollup: b.addresses,
		TrieNoAsyncFlush: b.trieNoAsyncFlush, NoHistoryIndexDelay: b.noHistoryIndexDelay}
}

func (b *nodeBoot) setConfig(c *NodeConfig) {
	b.nodeCfg, b.execCfg, b.stackCfg, b.addresses = c.Node, c.Exec, c.Stack, c.Rollup
	b.trieNoAsyncFlush, b.noHistoryIndexDelay = c.TrieNoAsyncFlush, c.NoHistoryIndexDelay
}

// bootNode opens h's databases and starts its nodes from h.boot, closing what it
// opened if the boot fails.
func bootNode(h *L2Handle) {
	b := h.boot
	t := b.t
	t.Helper()
	rb := rollbackGuard{e: h.e}
	defer rb.run()
	applyRPCFlag(b.execCfg, b.nodeCfg, b.stackCfg)
	if b.fatals != nil {
		// A restarted node's `WaitForFatal` waits for a fatal of its own.
		b.fatals = newExpectedFatals()
	}
	matchAnyTrustWriter(h.e.Spec, b.nodeCfg)

	// Stop cancels this ctx before shutting the node down, which lets the fatal
	// watcher suppress shutdown's context errors as it does at teardown.
	ctx, cancel := context.WithCancel(b.ctx)
	rb.stage(cancel)
	cacheConfig := gethexec.DefaultCacheConfigWithExtraFor(&b.execCfg.Caching, b.trieNoAsyncFlush, b.noHistoryIndexDelay)
	stack, executionDB, consensusDB, blockchain := createBlockChain(
		t, h.e, h.name, b.chainCfg, b.stackCfg, b.execCfg, cacheConfig, b.initMsg, b.arbOSInit, &b.initData)
	rb.stage(func() { cancel(); blockchain.Stop(); closeStack(h.name, stack) })

	var parentChain *parent.ParentChain
	if b.l1Client != nil {
		parentChain = newParentChain(t, ctx, b.l1Client, b.nodeCfg)
	}
	execNode, fatalCh := newExecNode(t, ctx, h.name, stack, executionDB, blockchain, b.execCfg, b.l1Client, parentChain)
	consensusNode := newConsensusNode(t, ctx, h.name, stack, execNode, consensusDB, b.nodeCfg, blockchain.Config(),
		b.l1Client, b.addresses, b.validatorTxOpts, b.posterTxOpts, b.dataSigner, fatalCh, b.blobReader, b.wasmRoot, parentChain, b.execClientOnly)

	if b.initMsg == nil {
		count, err := consensusNode.TxStreamer.GetMessageCount()
		if err != nil {
			t.Fatalf("%s GetMessageCount: %v", h.name, err)
		}
		// A restarted L2-only node already holds its init message as message 0.
		if count == 0 {
			if err := consensusNode.TxStreamer.AddFakeInitMessage(ctx); err != nil {
				t.Fatalf("AddFakeInitMessage: %v", err)
			}
		}
	}

	startNode(t, ctx, cancel, &rb, h, stack, execNode, consensusNode, fatalCh)
	rb.commit()
}

// chainConfigForSpec returns the dev-test chain config at the spec's ArbOS
// version, or at defaultArbOSVersion when the spec sets none.
func chainConfigForSpec(spec Spec) *params.ChainConfig {
	chainConfig := chaininfo.ArbitrumDevTestChainConfig()
	chainConfig.ArbitrumChainParams.InitialArbOSVersion = spec.ArbOSVersion.UnwrapOr(defaultArbOSVersion())
	return chainConfig
}

// stackConfigForSpec builds the L2 geth stack config for a spec.
func stackConfigForSpec(t *testing.T, spec Spec) *node.Config {
	cfg := testhelpers.CreateStackConfigForTest(t.TempDir())
	cfg.DBEngine = string(spec.DBEngine.UnwrapOr(DBEngineInMemory))
	// When the spec opts in, enable HTTP + WS endpoints on auto-assigned ports
	// so tests can dial them via L2Handle.HTTPClient / WSClient. overrides can override.
	if spec.ExposeRPC {
		cfg.HTTPHost = "127.0.0.1"
		cfg.WSHost = "127.0.0.1"
	}
	return cfg
}

// chainConfigFor returns the L2 chain config with the test's chain-config overrides applied.
// It fails t when an override changes the initial ArbOS version, which the run's spec would
// then misstate.
func chainConfigFor(t testing.TB, spec Spec, o overrides) *params.ChainConfig {
	t.Helper()
	chainConfig := chainConfigForSpec(spec)
	version := chainConfig.ArbitrumChainParams.InitialArbOSVersion
	for _, f := range o.ChainConfig {
		f(chainConfig)
	}
	if got := chainConfig.ArbitrumChainParams.InitialArbOSVersion; got != version {
		t.Fatalf("a WithChainConfigOverride hook changed InitialArbOSVersion from %d to %d; declare the version with WithArbOS", version, got)
	}
	return chainConfig
}

// newNodeConfig returns a node's harness defaults, with base as its consensus config
// and rollup as the contracts it reads.
func newNodeConfig(t *testing.T, spec Spec, base *arbnode.Config, rollup *chaininfo.RollupAddresses) *NodeConfig {
	t.Helper()
	return &NodeConfig{Node: cloneConfig(base), Exec: defaultExecConfig(t, spec.StateScheme), Stack: stackConfigForSpec(t, spec), Rollup: cloneRollup(rollup)}
}

// newSequencerConfig returns env.L2's config with the roles spec and o give it, before
// any hook runs. valnodeURL is unused unless the sequencer uses a valnode.
func newSequencerConfig(t *testing.T, spec Spec, o overrides, base *arbnode.Config, rollup *chaininfo.RollupAddresses, valnodeURL string) (*NodeConfig, gofakes3.Backend) {
	t.Helper()
	c := newNodeConfig(t, spec, base, rollup)
	if spec.L3 {
		c.Stack.HTTPHost = "127.0.0.1"
	}
	var addressFilter gofakes3.Backend
	if o.Sequencer.addressFilter {
		addressFilter = newAddressFilter(t, c.Exec)
	}
	if spec.Validate || spec.validatesOnRequest {
		if err := configureValidation(c, valnodeURL, spec.ChainTipRecorder, spec.Validate); err != nil {
			t.Fatal(err)
		}
	}
	if o.Sequencer.stakes {
		enableStaker(c, spec, "l2", 0)
	}
	if externalFollowerReadsFeed(spec, o.Followers) || (!spec.parentChain && len(o.Followers) > 0) {
		// The external follower verifies block hashes against this feed, and
		// a follower without a parent chain has no other source.
		c.Node.Feed.Output = wsbroadcastserver.DefaultTestBroadcasterConfig
		c.Node.Feed.Output.Enable = true
		c.Node.Feed.Output.Port = "0"
	}
	return c, addressFilter
}

// configureSequencer builds env.L2's config with the roles spec gives it.
func configureSequencer(t *testing.T, e *Env, spec Spec, o overrides, base *arbnode.Config, rollup *chaininfo.RollupAddresses) (*NodeConfig, gofakes3.Backend) {
	t.Helper()
	var valnodeURL string
	if spec.Validate || spec.validatesOnRequest {
		valnodeURL = mustValnodeURL(t, spec.validator.Unwrap(), "validation requested but no wasm machines found")
	}
	c, addressFilter := newSequencerConfig(t, spec, o, base, rollup, valnodeURL)
	if err := applyHooks(c, e, "l2", sequencerPins(spec, o), o.NodeConfig, o.Sequencer.config); err != nil {
		t.Fatal(err)
	}
	if o.coordinator != nil {
		o.coordinator.join(e, c, "l2")
	}
	return c, addressFilter
}

// applyRPCFlag connects consensus and execution over JSON-RPC when the test flag asks for it.
// Call it after the scenario's config mutators, which could otherwise undo the "self" wiring.
func applyRPCFlag(execCfg *gethexec.Config, nodeCfg *arbnode.Config, stackCfg *node.Config) {
	if *testflag.ConsensusExecutionInSameProcessUseRPC {
		configureConsensusExecutionOverRPC(execCfg, nodeCfg, stackCfg)
	}
}

// newL2Info returns the L2 accounts with the InitData overrides applied to the
// accounts and their genesis allocation.
func newL2Info(t *testing.T, chainConfig *params.ChainConfig, initData []func(*arbtest.BlockchainTestInfo)) *arbtest.BlockchainTestInfo {
	l2Info := arbtest.NewArbTestInfo(t, chainConfig.ChainID)
	for _, f := range initData {
		f(l2Info)
	}
	return l2Info
}

// createBlockChain builds the L2 stack, DBs, and blockchain. A nil initMsg
// synthesizes the L2-only fake message; L1 topologies pass the real one.
func createBlockChain(
	t *testing.T,
	e *Env,
	name string,
	chainConfig *params.ChainConfig,
	stackCfg *node.Config,
	execCfg *gethexec.Config,
	cacheConfig *core.BlockChainConfig,
	initMsg *arbostypes.ParsedInitMessage,
	arbOSInit *params.ArbOSInit,
	initData *statetransfer.ArbosInitializationInfo,
) (*node.Node, ethdb.Database, ethdb.Database, *core.BlockChain) {
	t.Helper()

	var stack *node.Node
	rb := rollbackGuard{e: e}
	defer rb.run()

	var err error
	stack, err = node.New(stackCfg)
	if err != nil {
		t.Fatalf("node.New: %v", err)
	}
	rb.stage(func() { closeStack(name, stack) })

	memory := stackCfg.DBEngine == env.MemoryDB
	executionDB := rawdb.WrapDatabaseWithWasm(
		openStackDB(t, stack, memory, "l2chaindata", false),
		openStackDB(t, stack, memory, "wasm", true))
	consensusDB := openStackDB(t, stack, memory, "arbitrumdata", true)

	if initMsg == nil {
		serializedChainConfig, err := json.Marshal(chainConfig)
		if err != nil {
			t.Fatalf("marshal chainConfig: %v", err)
		}
		initMsg = &arbostypes.ParsedInitMessage{
			ChainId:               chainConfig.ChainID,
			InitialL1BaseFee:      arbostypes.DefaultInitialL1BaseFee,
			ChainConfig:           chainConfig,
			SerializedChainConfig: serializedChainConfig,
		}
	}

	initReader := statetransfer.NewMemoryInitDataReader(initData)
	blockchain, err := gethexec.WriteOrTestBlockChain(
		executionDB, cacheConfig, initReader, chainConfig, arbOSInit, liveTracer(t, execCfg), initMsg,
		&gethexec.ConfigDefault.TxIndexer, 0)
	if err != nil {
		t.Fatalf("WriteOrTestBlockChain: %v", err)
	}
	// The same boot-time chain sanity check cmd/nitro runs on every node start.
	if err := nitroinit.ValidateBlockChain(blockchain, chainConfig); err != nil {
		t.Fatalf("ValidateBlockChain: %v", err)
	}

	rb.commit()
	return stack, executionDB, consensusDB, blockchain
}

// openStackDB opens a named stack database, or a fresh in-memory one when memory is set.
func openStackDB(t *testing.T, stack *node.Node, memory bool, name string, noFreezer bool) ethdb.Database {
	t.Helper()
	if memory {
		return rawdb.NewMemoryDatabase()
	}
	db, err := stack.OpenDatabaseWithOptions(name, node.DatabaseOptions{
		MetricsNamespace:   name + "/",
		PebbleExtraOptions: conf.PersistentConfigDefault.Pebble.ExtraOptions(name),
		NoFreezer:          noFreezer,
	})
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	return db
}

// newExecNode creates the execution node and its fatal-error channel, wiring
// the optional parent-chain client. Fails the test on error.
func newExecNode(t *testing.T, ctx context.Context, name string, stack *node.Node, executionDB ethdb.Database, blockchain *core.BlockChain, execCfg *gethexec.Config, parentClient *ethclient.Client, parentChain *parent.ParentChain) (*gethexec.ExecutionNode, chan error) {
	t.Helper()
	fatalCh := make(chan error, 10)
	parentClientOpt := containers.None[*ethclient.Client]()
	if parentClient != nil {
		parentClientOpt = containers.Some(parentClient)
	}
	execNode, err := gethexec.CreateExecutionNode(ctx, stack, executionDB, blockchain, newConfigFetcher(execCfg),
		gethexec.WithL1Client(parentClientOpt), gethexec.WithParentChain(parentChain), gethexec.WithFatalErrChan(fatalCh))
	if err != nil {
		t.Fatalf("%s CreateExecutionNode: %v", name, err)
	}
	return execNode, fatalCh
}

// newConsensusNode creates the consensus node with the given parent-chain
// wiring and signing identities. Fails the test on error.
func newConsensusNode(t *testing.T, ctx context.Context, name string, stack *node.Node, execNode *gethexec.ExecutionNode, consensusDB ethdb.Database, nodeConfig *arbnode.Config, chainConfig *params.ChainConfig, parentClient *ethclient.Client, addresses *chaininfo.RollupAddresses, txOptsValidator *bind.TransactOpts, txOptsBatchPoster *bind.TransactOpts, dataSigner signature.DataSignerFunc, fatalCh chan error, blobReader containers.Option[daprovider.BlobReader], wasmRoot common.Hash, parentChain *parent.ParentChain, execClientOnly bool) *arbnode.Node {
	t.Helper()
	var consensusNode *arbnode.Node
	var err error
	if execClientOnly {
		consensusNode, err = arbnode.CreateConsensusNodeConnectedWithSimpleExecutionClient(
			ctx, stack, execNode, consensusDB, newConfigFetcher(nodeConfig), chainConfig, parentClient,
			addresses, txOptsValidator, txOptsBatchPoster, dataSigner, fatalCh, blobReader, wasmRoot, parentChain)
	} else {
		consensusNode, err = arbnode.CreateConsensusNode(
			ctx, stack, execNode, consensusDB, newConfigFetcher(nodeConfig), chainConfig, parentClient,
			addresses, txOptsValidator, txOptsBatchPoster, dataSigner, fatalCh, blobReader, wasmRoot, parentChain)
	}
	if err != nil {
		t.Fatalf("%s CreateConsensusNode: %v", name, err)
	}
	return consensusNode
}

// moduleRootFor returns the root the rollup deploys on: WithModuleRoot's machine, or else the
// `latest` machine's, which is the zero hash when none is built.
func moduleRootFor(t testing.TB, spec Spec) common.Hash {
	t.Helper()
	locator, err := server_common.NewMachineLocator("")
	if err != nil {
		t.Fatalf("NewMachineLocator: %v", err)
	}
	if spec.moduleRoot == "" {
		return locator.LatestWasmModuleRoot()
	}
	root, err := namedModuleRoot(locator, spec.moduleRoot)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// namedModuleRoot reads machine's root. The valnode serves a root only from a directory named by
// its hash, so a root with no such directory is an error too.
func namedModuleRoot(locator *server_common.MachineLocator, machine string) (common.Hash, error) {
	dir := locator.RootPath()
	if dir == "" {
		return common.Hash{}, fmt.Errorf("systest: WithModuleRoot(%q) found no machines; run `make build-replay-env`, then build the machine (`make download-published-machine` for the published one)", machine)
	}
	data, err := os.ReadFile(filepath.Join(dir, machine, "module-root.txt"))
	if err != nil {
		return common.Hash{}, fmt.Errorf("systest: WithModuleRoot(%q) needs the machine under %s (`make download-published-machine` for the published one): %w", machine, dir, err)
	}
	root := common.HexToHash(strings.TrimSpace(string(data)))
	if !slices.Contains(locator.ModuleRoots(), root) {
		return common.Hash{}, fmt.Errorf("systest: WithModuleRoot(%q) needs %s for the validation server to load its root", machine, filepath.Join(dir, root.Hex()))
	}
	return root, nil
}

// startNode wires the built pieces into h and starts its nodes with the fatal
// watcher and clients.
func startNode(t *testing.T, ctx context.Context, cancel context.CancelFunc, rb *rollbackGuard, h *L2Handle, stack *node.Node, execNode *gethexec.ExecutionNode, consensusNode *arbnode.Node, fatalCh chan error) {
	t.Helper()
	h.stack = stack
	h.execNode = execNode
	h.consensus = consensusNode
	cleanup, err := execution_consensus.InitAndStartExecutionAndConsensusNodes(ctx, h.stack, h.execNode, h.consensus)
	if err != nil {
		rb.stage(cancel)
		for len(fatalCh) > 0 {
			t.Logf("%s fatal during InitAndStart: %v", h.name, <-fatalCh)
		}
		if h.boot.fatals != nil {
			// The inbox reader's fatal can fail the start, which has already stopped both nodes, so
			// the fatal is recorded for `WaitForFatal` instead of failing the test.
			h.boot.fatals.record(err)
			cancel()
			return
		}
		t.Fatalf("%s InitAndStart: %v", h.name, err)
	}
	// Start the fatal watcher as soon as the nodes run, so a fatal during client
	// setup or becomeChainOwner is reported rather than buffered then possibly lost.
	onFatal := h.e.reportFatal
	if h.boot.fatals != nil {
		onFatal = h.boot.fatals.record
	}
	stopWatcher := startFatalWatcher(ctx, fatalCh, onFatal)
	rb.stage(func() { cancel(); cleanup(); stopWatcher() })

	var closeClients func()
	h.Client, h.HTTPClient, h.WSClient, closeClients = nodeClients(t, h.stack, h.e.Spec.ExposeRPC)
	// Stop nodes (joins fatalCh senders) → drain watcher → close clients.
	h.stopMu.Lock()
	h.stop = func() {
		cancel()
		cleanup()
		stopWatcher()
		closeClients()
	}
	h.stopMu.Unlock()
}

// nodeClients attaches the in-process stack client plus dials the HTTP/WS
// endpoints when rpc is set, returning a combined closer.
func nodeClients(t *testing.T, stack *node.Node, rpc bool) (client, httpClient, wsClient *ethclient.Client, closeClients func()) {
	client = ethclient.NewClient(stack.Attach())
	closeClients = func() {
		client.Close()
		if httpClient != nil {
			httpClient.Close()
		}
		if wsClient != nil {
			wsClient.Close()
		}
	}
	if rpc {
		var rb rollbackGuard
		defer rb.run()
		rb.stage(closeClients)
		httpClient = dialOptional(t, stack.HTTPEndpoint())
		wsClient = dialOptional(t, stack.WSEndpoint())
		rb.commit()
	}
	return client, httpClient, wsClient, closeClients
}

// becomeChainOwner makes the Owner account a chain owner — required by most
// tests. From ArbOS 70 it also makes Owner a Stylus activator. No-op when the
// spec opts out via WithoutChainOwner.
func becomeChainOwner(t *testing.T, ctx context.Context, spec Spec, chainConfig *params.ChainConfig, client *ethclient.Client, l2Info *arbtest.BlockchainTestInfo) {
	t.Helper()
	if spec.SkipChainOwner {
		return
	}
	debugAuth := l2Info.GetDefaultTransactOpts("Owner", ctx)
	arbDebug, err := precompilesgen.NewArbDebug(types.ArbDebugAddress, client)
	if err != nil {
		t.Fatalf("NewArbDebug: %v", err)
	}
	tx, err := arbDebug.BecomeChainOwner(&debugAuth)
	if err != nil {
		t.Fatalf("BecomeChainOwner: %v", err)
	}
	if _, err := ensureTxSucceeded(ctx, client, tx); err != nil {
		t.Fatal(err)
	}
	if chainConfig.ArbitrumChainParams.InitialArbOSVersion < params.ArbosVersion_70 {
		return
	}
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, client)
	if err != nil {
		t.Fatalf("NewArbOwner: %v", err)
	}
	tx, err = arbOwner.AddWasmActivator(&debugAuth, debugAuth.From)
	if err != nil {
		t.Fatalf("AddWasmActivator: %v", err)
	}
	if _, err := ensureTxSucceeded(ctx, client, tx); err != nil {
		t.Fatal(err)
	}
}

// rollbackGuard runs the staged cleanup unless commit() was called: builders
// stage partial teardown so a mid-build failure (Fatalf/Goexit) leaks nothing.
type rollbackGuard struct {
	fn   func()
	done bool
	// e, when set, bounds the cleanup the way a scenario's Stop is bounded.
	e *Env
}

func (r *rollbackGuard) stage(fn func()) { r.fn = fn }
func (r *rollbackGuard) commit()         { r.done = true }
func (r *rollbackGuard) run() {
	if r.done || r.fn == nil {
		return
	}
	if r.e == nil {
		r.fn()
		return
	}
	// boundedStop marks the env when the rollback leaks. Teardown reads that mark and
	// abandons the env.
	r.e.boundedStop(fmt.Sprintf("build rollback for %q", r.e.Spec.Name), r.fn)
}

// closeStack closes a node stack on teardown, logging (not dropping) any close
// error so a leaked port/datadir is diagnosable. Matches InitAndStart's cleanup,
// which logs rather than fails — a benign close shouldn't flake a passing test.
func closeStack(name string, stack *node.Node) {
	if err := stack.Close(); err != nil {
		log.Printf("systest: %s stack close: %v", name, err)
	}
}

// startFatalWatcher drains consensus-node fatals on a goroutine until the
// returned stopper is called, passing each to `onFatal`.
func startFatalWatcher(ctx context.Context, fatalCh <-chan error, onFatal func(error)) func() {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go watchFatalChan(ctx, done, fatalCh, onFatal, &wg)
	return func() {
		close(done)
		wg.Wait()
	}
}

// watchFatalChan passes consensus-node fatals to `onFatal`. Exits after `done` is
// closed and `ch` is drained.
func watchFatalChan(ctx context.Context, done <-chan struct{}, ch <-chan error, onFatal func(error), wg *sync.WaitGroup) {
	defer wg.Done()
	report := func(err error) {
		// Suppress ctx errors only during teardown (ctx done); a fatal wrapping a
		// deadline while the test is live is real.
		if suppressedAtShutdown(ctx, err) {
			return
		}
		onFatal(err)
	}
	for {
		select {
		case <-done:
			for {
				select {
				case err := <-ch:
					report(err)
				default:
					return
				}
			}
		case err := <-ch:
			report(err)
		}
	}
}
