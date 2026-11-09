// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/johannesboyne/gofakes3"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbnode/parent"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/broadcastclient"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/execution_consensus"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	testenv "github.com/offchainlabs/nitro/util/testhelpers/env"
)

// followerParams is one follower to build. A staking follower posts from
// stakerAccount(stakerIndex), which a Safe fast-confirmer has to own.
type followerParams struct {
	name        string
	external    bool
	stakerIndex int // meaningful only when spec.stakes is set
	spec        nodeSpec
}

// followersFor lists the declared followers, each staking follower with its index
// among the staking nodes.
func followersFor(o overrides) []followerParams {
	staker := 0
	if o.Sequencer.stakes {
		staker++
	}
	out := make([]followerParams, len(o.Followers))
	for i, fs := range o.Followers {
		out[i] = followerParams{name: followerName("follower", i), spec: fs}
		if fs.stakes {
			out[i].stakerIndex = staker
			staker++
		}
	}
	return out
}

func followerName(prefix string, i int) string {
	if i == 0 {
		return prefix
	}
	return fmt.Sprintf("%s%d", prefix, i+1)
}

// buildFollowerNode spins a follower of seq that reads seq's batches from its
// parent chain, whose accounts are parentInfo and whose deployed rollup is rollup.
// With a nil parentInfo, the follower reads seq's feed instead.
func buildFollowerNode(t *testing.T, ctx context.Context, spec Spec, overrides overrides, env *Env, parentInfo *arbtest.BlockchainTestInfo, seq *L2Handle, rollup *chaininfo.RollupAddresses, fp followerParams) *L2Handle {
	t.Helper()

	var feedURL string
	if parentInfo == nil {
		feedURL = seq.FeedURL()
	}
	if fp.external {
		return buildExternalFollowerNode(t, ctx, spec, overrides, env, fp, rollup, feedURL)
	}

	var valnodeURL string
	if fp.spec.usesValnode() {
		valnodeURL = mustValnodeURL(t, spec.validator.Unwrap(), "follower validation requires wasm machines")
	}
	cfg, addressFilter := newFollowerConfig(t, spec, fp, rollup, feedURL, valnodeURL)
	pins := followerPins(spec, fp)
	if err := applyHooks(cfg, env, fp.name, pins, overrides.NodeConfig, fp.spec.config); err != nil {
		t.Fatal(err)
	}
	if fp.spec.sequences && overrides.coordinator != nil {
		overrides.coordinator.join(env, cfg, fp.name)
	}
	var validatorTxOpts *bind.TransactOpts
	if fp.spec.stakes {
		validatorTxOpts = stakerTxOpts(ctx, parentInfo, fp.stakerIndex)
	}

	h := &L2Handle{
		ChainHandle:   ChainHandle{Info: seq.Info, e: env, name: fp.name},
		addressFilter: addressFilter,
		boot: &nodeBoot{
			t: t, ctx: ctx,
			nodeCfg: cfg.Node, execCfg: cfg.Exec, stackCfg: cfg.Stack, chainCfg: seq.boot.chainCfg, arbOSInit: seq.boot.arbOSInit,
			initData: seq.boot.initData, initMsg: seq.boot.initMsg, l1Client: seq.boot.l1Client, addresses: cfg.Rollup,
			validatorTxOpts: validatorTxOpts, posterTxOpts: seq.boot.posterTxOpts, dataSigner: seq.boot.dataSigner,
			blobReader: seq.boot.blobReader, wasmRoot: seq.boot.wasmRoot, execClientOnly: fp.spec.execClientOnly,
			trieNoAsyncFlush: cfg.TrieNoAsyncFlush, noHistoryIndexDelay: cfg.NoHistoryIndexDelay, pins: pins,
		},
		unstarted:       fp.spec.startsLater,
		parentChainOnly: fp.spec.parentChainOnly,
	}
	if fp.spec.parentChainFaults {
		h.boot.injectParentChainFaults()
	}
	if fp.spec.expectsFatal {
		h.boot.fatals = newExpectedFatals()
	}
	if !h.unstarted {
		bootNode(h)
	}
	return h
}

// newFollowerConfig returns a follower's config with the roles fp gives it, before any
// hook runs. A follower given a feedURL reads that feed instead of a parent chain.
// valnodeURL is unused unless the follower uses a valnode.
func newFollowerConfig(t *testing.T, spec Spec, fp followerParams, rollup *chaininfo.RollupAddresses, feedURL, valnodeURL string) (*NodeConfig, gofakes3.Backend) {
	t.Helper()
	base := arbnode.ConfigDefaultL1NonSequencerTest()
	switch {
	case feedURL != "":
		base = arbnode.ConfigDefaultL2Test()
	case fp.spec.sequences:
		base = arbnode.ConfigDefaultL1Test()
	}
	c := newNodeConfig(t, spec, base, rollup)
	var addressFilter gofakes3.Backend
	if fp.spec.addressFilter {
		addressFilter = newAddressFilter(t, c.Exec)
	}
	if fp.spec.sequences {
		// The sequencer's batch poster already signs with the same L1 key.
		c.Node.BatchPoster.Enable = false
	} else {
		// ForwardingTarget "null" makes sends to a non-sequencing follower fail loudly instead of
		// silently forking the chain.
		c.Exec.Sequencer.Enable = false
	}
	if feedURL != "" {
		c.Node.Feed.Input = broadcastclient.DefaultTestConfig
		c.Node.Feed.Input.URL = []string{feedURL}
	}
	if fp.spec.usesValnode() {
		if err := configureValidation(c, valnodeURL, spec.ChainTipRecorder, fp.spec.validates); err != nil {
			t.Fatal(err)
		}
	}
	if fp.spec.stakes {
		enableStaker(c, spec, fp.name, fp.stakerIndex)
	}
	return c, addressFilter
}

// enableStaker turns on a node's staker with the harness's default strategy, which
// the node's Config hooks can change.
func enableStaker(c *NodeConfig, spec Spec, name string, staker int) {
	c.Node.Staker.Enable = true
	c.Node.Staker.Strategy = "MakeNodes"
	tuneBoldStakerForSimulatedL1(c.Node, fastConfirms(spec, staker), name)
}

// fastConfirms keeps fast confirmation off a staker that isn't an EOA confirmer,
// because BOLD would stall reading that EOA's Safe owners.
func fastConfirms(spec Spec, staker int) bool {
	if spec.fastConfirm.IsNone() {
		return false
	}
	return spec.fastConfirm.Unwrap().safe || staker == 0
}

// tuneBoldStakerForSimulatedL1 keeps the staker responsive on the devnet parent chain,
// which finalizes in 32-block epochs and holds no batch yet when the follower starts.
func tuneBoldStakerForSimulatedL1(nodeConfig *arbnode.Config, fastConfirm bool, validatorName string) {
	nodeConfig.Bold.AssertionPostingInterval = time.Second
	nodeConfig.Bold.AssertionScanningInterval = time.Second
	nodeConfig.Bold.RPCBlockNumber = "latest"
	nodeConfig.Bold.StateProviderConfig.CheckBatchFinality = false
	nodeConfig.Bold.StateProviderConfig.ValidatorName = validatorName
	if fastConfirm {
		nodeConfig.Bold.EnableFastConfirmation = true
		// The confirmation loop retries every minute by default. Under ordinary
		// confirmation a per-second retry on every posted assertion starves the
		// parent chain a scenario is mining, turning a 70s wait into a timeout.
		nodeConfig.Bold.AssertionConfirmingInterval = time.Second
	}
}

// applyExternalFollowerHooks expects the caller to set any feed first, so a `Config` hook can
// replace the feed URL.
func applyExternalFollowerHooks(cfg *NodeConfig, env *Env, spec Spec, o overrides, fp followerParams) error {
	if err := applyHooks(cfg, env, fp.name, parentChainOnlyPins(fp.spec), o.NodeConfig, nil); err != nil {
		return err
	}
	if err := applyHooks(cfg, env, fp.name, externalFollowerPins(spec, fp), nil, fp.spec.config); err != nil {
		return err
	}
	if externalFollowerReadsFeed(spec, o.Followers) && len(cfg.Node.Feed.Input.URL) == 0 {
		return fmt.Errorf("systest: %s: a hook cleared Node.Feed.Input.URL. The external follower checks block hashes against a feed, so keep a feed URL or register the test with WithoutExternalFollower()", fp.name)
	}
	return nil
}

// buildExternalFollowerNode attaches the shared external exec client as the
// follower: consensus runs in-process and drives it over the execution RPC.
func buildExternalFollowerNode(t *testing.T, ctx context.Context, spec Spec, overrides overrides, env *Env, fp followerParams, rollup *chaininfo.RollupAddresses, feedURL string) *L2Handle {
	t.Helper()

	// Message 0 is the init message; consensus digests from message 1, so the
	// harness re-delivers it to the freshly reset exec client itself.
	initMsg, err := env.L2.consensus.TxStreamer.GetMessage(0)
	if err != nil {
		t.Fatalf("systest: sequencer init message: %v", err)
	}
	reth, release := followerExecs.acquire(t, ctx, spec.FollowerExec, initMsg, &env.L2.boot.initData, env.L2.boot.arbOSInit)
	rb := rollbackGuard{e: env}
	rb.stage(release)
	defer rb.run()

	// The chain spec must reproduce the harness genesis; catch drift loudly
	// instead of via a confusing parity mismatch at block 0.
	seqGenesis, err := env.L2.Client.HeaderByNumber(ctx, common.Big0)
	if err != nil {
		t.Fatalf("systest: sequencer genesis header: %v", err)
	}
	followerGenesis, err := ethclient.NewClient(reth.rpc).HeaderByNumber(ctx, common.Big0)
	if err != nil {
		t.Fatalf("systest: follower genesis header: %v", err)
	}
	if seqGenesis.Hash() != followerGenesis.Hash() {
		t.Fatalf("systest: genesis mismatch: sequencer %s, external follower %s; the follower chain spec no longer reproduces the harness genesis", seqGenesis.Hash(), followerGenesis.Hash())
	}

	chainConfig := chainConfigFor(t, spec, overrides)
	cfg, _ := newFollowerConfig(t, spec, fp, rollup, feedURL, "")
	if externalFollowerReadsFeed(spec, overrides.Followers) {
		// The sequencer's feed carries its block hash per message; the follower's
		// consensus verifies each digest against it and fatals on mismatch.
		cfg.Node.Feed.Input = broadcastclient.DefaultTestConfig
		cfg.Node.Feed.Input.URL = []string{env.L2.FeedURL()}
	}
	if err := applyExternalFollowerHooks(cfg, env, spec, overrides, fp); err != nil {
		t.Fatal(err)
	}
	applyRPCFlag(cfg.Exec, cfg.Node, cfg.Stack)
	cfg.Node.ExecutionRPCClient.URL = reth.httpURL
	nodeConfig, stackCfg := cfg.Node, cfg.Stack

	stack, err := node.New(stackCfg)
	if err != nil {
		t.Fatalf("node.New: %v", err)
	}
	rb.stage(func() { closeStack(fp.name, stack); release() })
	consensusDB := openStackDB(t, stack, stackCfg.DBEngine == testenv.MemoryDB, "arbitrumdata", true)

	fatalCh := make(chan error, 10)
	l1Client := env.L2.boot.l1Client
	var parentChain *parent.ParentChain
	if l1Client != nil {
		parentChain = newParentChain(t, ctx, l1Client, nodeConfig)
	}
	consensusNode := newConsensusNode(t, ctx, fp.name, stack, nil, consensusDB, nodeConfig, chainConfig,
		l1Client, cfg.Rollup, nil, nil, nil, fatalCh, env.L2.boot.blobReader, env.L2.boot.wasmRoot,
		parentChain, fp.spec.execClientOnly)
	if l1Client == nil {
		// Consensus doesn't ingest feed messages until it holds message 0. An L1 follower reads
		// that message from its inbox, so a follower with no L1 is given it here.
		if err := consensusNode.TxStreamer.AddMessages(ctx, 0, false, []arbostypes.MessageWithMetadata{*initMsg}, nil); err != nil {
			t.Fatalf("systest: follower init message: %v", err)
		}
	}

	h := &L2Handle{
		ChainHandle:     ChainHandle{Info: env.L2.Info, e: env, name: fp.name},
		stack:           stack,
		consensus:       consensusNode,
		externalCfg:     &NodeConfig{Node: nodeConfig, Stack: stackCfg, Rollup: cfg.Rollup},
		parentChainOnly: fp.spec.parentChainOnly,
	}
	cleanup, err := execution_consensus.InitAndStartExecutionAndConsensusNodes(ctx, stack, nil, consensusNode)
	if err != nil {
		consensusNode.StopAndWait()
		for len(fatalCh) > 0 {
			t.Logf("follower fatal during InitAndStart: %v", <-fatalCh)
		}
		t.Fatalf("follower InitAndStart: %v", err)
	}
	stopWatcher := startFatalWatcher(ctx, fatalCh, env.reportFatal)
	rb.stage(func() { cleanup(); stopWatcher(); release() })

	client, err := reth.dialClient(ctx)
	if err != nil {
		t.Fatalf("dial external follower: %v", err)
	}
	h.Client = client

	h.stop = func() {
		cleanup()
		stopWatcher()
		client.Close()
		release()
	}
	rb.stage(h.stopNode)
	rb.commit()
	return h
}
