// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/broadcastclient"
	"github.com/offchainlabs/nitro/execution_consensus"
	testenv "github.com/offchainlabs/nitro/util/testhelpers/env"
)

// buildMultiNodeStack builds a sequencer stack plus its followers.
func buildMultiNodeStack(t *testing.T, ctx context.Context, spec Spec, overrides overrides) (*Env, func()) {
	t.Helper()

	env, seqCleanup := buildL1L2Node(t, ctx, spec, overrides)
	cleanup := func() {
		for _, f := range slices.Backward(env.L2Followers) {
			f.Stop()
		}
		seqCleanup()
	}
	// Tear down what was built if a later follower's build fails (Goexit).
	var rb rollbackGuard
	rb.stage(cleanup)
	defer rb.run()

	for _, fp := range followersFor(overrides) {
		env.L2Followers = append(env.L2Followers, buildFollowerNode(t, ctx, spec, overrides, env, fp))
	}

	rb.commit()
	return env, cleanup
}

// followerParams is one follower to build. A staking follower posts from
// stakerAccount(staker), which a Safe fast-confirmer has to own.
type followerParams struct {
	name   string
	staker int
	spec   nodeSpec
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
		out[i] = followerParams{name: "follower", spec: fs}
		if i > 0 {
			out[i].name = fmt.Sprintf("follower%d", i+1)
		}
		if fs.stakes {
			out[i].staker = staker
			staker++
		}
	}
	return out
}

// resolveNodes makes a staker confirm assertions without posting its own.
func resolveNodes(c *NodeConfig, _ *Env) {
	c.Node.Staker.Strategy = "ResolveNodes"
}

// buildFollowerNode spins a follower L2 reusing the sequencer's L1 setup.
func buildFollowerNode(t *testing.T, ctx context.Context, spec Spec, overrides overrides, env *Env, fp followerParams) *L2Handle {
	t.Helper()

	if spec.FollowerExec != "" {
		return buildExternalFollowerNode(t, ctx, spec, overrides, env)
	}

	baseNodeConfig := arbnode.ConfigDefaultL1NonSequencerTest()
	if fp.spec.sequences {
		baseNodeConfig = arbnode.ConfigDefaultL1Test()
	}
	chainConfig := chainConfigFor(spec, overrides)
	cfg := configureNode(t, env, spec, overrides, fp.spec, baseNodeConfig, func(c *NodeConfig) {
		if fp.spec.sequences {
			// The sequencer's batch poster already signs with the same L1 key.
			c.Node.BatchPoster.Enable = false
		} else {
			// ForwardingTarget "null" makes sends to a non-sequencing follower fail loudly instead of
			// silently forking the chain.
			c.Exec.Sequencer.Enable = false
		}
		if fp.spec.validates {
			mustEnableValidation(t, spec.validator.Unwrap(), c, spec.ChainTipRecorder, "follower validation requires wasm machines")
		}
		if fp.spec.stakes {
			enableStaker(c, spec, fp.name, fp.staker)
		}
	}, func(c *NodeConfig) {
		if fp.spec.validates {
			mustCheckValidation(t, c, spec.ChainTipRecorder)
		}
		if fp.spec.sequences && overrides.coordinator != nil {
			overrides.coordinator.join(env, c.Node, fp.name)
		}
	})
	var validatorTxOpts *bind.TransactOpts
	if fp.spec.stakes {
		validatorTxOpts = stakerTxOpts(ctx, env.L1.Info, fp.staker)
	}

	seqTxOpts, dataSigner := sequencerCredentials(ctx, env.L1.Info)
	h := &L2Handle{
		ChainHandle: ChainHandle{Info: env.L2.Info, e: env, name: fp.name},
		boot: &nodeBoot{
			t: t, ctx: ctx,
			nodeCfg: cfg.Node, execCfg: cfg.Exec, stackCfg: cfg.Stack, chainCfg: chainConfig, arbOSInit: spec.arbOSInit,
			initData: env.L2.boot.initData, initMsg: env.L1.initMsg, l1Client: env.L1.Client, addresses: env.L2.boot.addresses,
			validatorTxOpts: validatorTxOpts, posterTxOpts: seqTxOpts, dataSigner: dataSigner,
			blobReader: env.L1.blobReader, wasmRoot: env.L1.wasmRoot, execClientOnly: fp.spec.execClientOnly,
		},
	}
	bootNode(h)
	return h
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

// buildExternalFollowerNode attaches the shared external exec client as the
// follower: consensus runs in-process and drives it over the execution RPC.
func buildExternalFollowerNode(t *testing.T, ctx context.Context, spec Spec, overrides overrides, env *Env) *L2Handle {
	t.Helper()

	// Message 0 is the init message; consensus digests from message 1, so the
	// harness re-delivers it to the freshly reset exec client itself.
	initMsg, err := env.L2.Consensus.TxStreamer.GetMessage(0)
	if err != nil {
		t.Fatalf("systest: sequencer init message: %v", err)
	}
	reth, release := followerExecs.acquire(t, ctx, spec.FollowerExec, initMsg)
	var rb rollbackGuard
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

	chainConfig := chainConfigFor(spec, overrides)
	cfg := configureNode(t, env, spec, overrides, nodeSpec{}, arbnode.ConfigDefaultL1NonSequencerTest(), func(*NodeConfig) {}, func(c *NodeConfig) {
		applyRPCFlag(c.Exec, c.Node, c.Stack)
		c.Node.ExecutionRPCClient.URL = reth.httpURL
		// The sequencer's feed carries its block hash per message; the follower's
		// consensus verifies each digest against it and fatals on mismatch.
		c.Node.Feed.Input = broadcastclient.DefaultTestConfig
		c.Node.Feed.Input.URL = []string{fmt.Sprintf("ws://%s/feed", env.L2.Consensus.BroadcastServer.ListenerAddr())}
	})
	nodeConfig, stackCfg := cfg.Node, cfg.Stack

	stack, err := node.New(stackCfg)
	if err != nil {
		t.Fatalf("node.New: %v", err)
	}
	rb.stage(func() { closeStack("follower", stack); release() })
	consensusDB := openStackDB(t, stack, stackCfg.DBEngine == testenv.MemoryDB, "arbitrumdata", true)

	fatalCh := make(chan error, 10)
	consensusNode := newConsensusNode(t, ctx, "follower", stack, nil, consensusDB, nodeConfig, chainConfig,
		env.L1.Client, env.L2.Consensus.DeployInfo, nil, nil, nil, fatalCh, env.L1.blobReader, env.L1.wasmRoot,
		newParentChain(t, ctx, env.L1.Client, nodeConfig), false)

	h := &L2Handle{
		ChainHandle: ChainHandle{Info: env.L2.Info, e: env, name: "follower"},
		Stack:       stack,
		Consensus:   consensusNode,
	}
	cleanup, err := execution_consensus.InitAndStartExecutionAndConsensusNodes(ctx, stack, nil, consensusNode)
	if err != nil {
		consensusNode.StopAndWait()
		for len(fatalCh) > 0 {
			t.Logf("follower fatal during InitAndStart: %v", <-fatalCh)
		}
		t.Fatalf("follower InitAndStart: %v", err)
	}
	stopWatcher := startFatalWatcher(ctx, env, fatalCh)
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
	rb.stage(h.Stop)
	rb.commit()
	return h
}
