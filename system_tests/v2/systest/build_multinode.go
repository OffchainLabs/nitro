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
// Under TopologyStakingValidation the follower also runs block validation and a staker.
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

	for i, fs := range overrides.Followers {
		name := "follower"
		if i > 0 {
			name = fmt.Sprintf("follower%d", i+1)
		}
		env.L2Followers = append(env.L2Followers, buildFollowerNode(t, ctx, spec, overrides, env, name, fs))
	}

	rb.commit()
	return env, cleanup
}

// buildFollowerNode spins a follower L2 reusing the sequencer's L1 setup.
// Under TopologyStakingValidation it also runs block validation and a staker.
func buildFollowerNode(t *testing.T, ctx context.Context, spec Spec, overrides overrides, env *Env, name string, fs followerSpec) *L2Handle {
	t.Helper()

	if spec.FollowerExec != "" {
		return buildExternalFollowerNode(t, ctx, spec, overrides, env)
	}

	baseNodeConfig := arbnode.ConfigDefaultL1NonSequencerTest()
	if fs.sequences {
		baseNodeConfig = arbnode.ConfigDefaultL1Test()
	}
	nodeConfig, chainConfig, execCfg, stackCfg := seedConfigs(t, spec, overrides, baseNodeConfig)
	if fs.sequences {
		// The sequencer's batch poster already signs with the same L1 key.
		nodeConfig.BatchPoster.Enable = false
	} else {
		// ForwardingTarget "null" makes sends to a non-sequencing follower fail loudly instead of
		// silently forking the chain.
		execCfg.Sequencer.Enable = false
	}

	if fs.validates {
		mustEnableValidation(t, execCfg, nodeConfig, "follower validation requires wasm machines")
	}
	var validatorTxOpts *bind.TransactOpts
	if spec.Topology == TopologyStakingValidation {
		nodeConfig.Staker.Enable = true
		nodeConfig.Staker.Strategy = "MakeNodes"
		tuneBoldStakerForSimulatedL1(nodeConfig)
		opts := env.L1.Info.GetDefaultTransactOpts("Validator", ctx)
		validatorTxOpts = &opts
	}
	for _, f := range fs.node {
		f(nodeConfig, env)
	}
	for _, f := range fs.exec {
		f(execCfg, env)
	}
	for _, f := range fs.stack {
		f(stackCfg, env)
	}
	applyRPCFlag(execCfg, nodeConfig, stackCfg)

	var rb rollbackGuard
	defer rb.run()

	seqTxOpts, dataSigner := sequencerCredentials(ctx, env.L1.Info)
	h := &L2Handle{
		ChainHandle: ChainHandle{Info: env.L2.Info, e: env, name: name},
		boot: &nodeBoot{
			t: t, ctx: ctx,
			nodeCfg: nodeConfig, execCfg: execCfg, stackCfg: stackCfg, chainCfg: chainConfig, arbOSInit: spec.arbOSInit,
			initData: env.L2.boot.initData, initMsg: env.L1.initMsg, l1Client: env.L1.Client, addresses: env.L2.boot.addresses,
			validatorTxOpts: validatorTxOpts, posterTxOpts: seqTxOpts, dataSigner: dataSigner,
			blobReader: env.L1.blobReader, wasmRoot: env.L1.wasmRoot, execClientOnly: fs.execClientOnly,
		},
	}
	bootNode(&rb, h, nil)

	rb.commit()
	return h
}

// tuneBoldStakerForSimulatedL1 keeps the staker responsive on the devnet parent chain,
// which finalizes in 32-block epochs and holds no batch yet when the follower starts.
func tuneBoldStakerForSimulatedL1(nodeConfig *arbnode.Config) {
	nodeConfig.Bold.AssertionPostingInterval = time.Second
	nodeConfig.Bold.AssertionScanningInterval = time.Second
	nodeConfig.Bold.RPCBlockNumber = "latest"
	nodeConfig.Bold.StateProviderConfig.CheckBatchFinality = false
	nodeConfig.Bold.StateProviderConfig.ValidatorName = "follower"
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

	nodeConfig, chainConfig, execCfg, stackCfg := seedConfigs(t, spec, overrides, arbnode.ConfigDefaultL1NonSequencerTest())
	applyRPCFlag(execCfg, nodeConfig, stackCfg)
	nodeConfig.ExecutionRPCClient.URL = reth.httpURL
	// The sequencer's feed carries its block hash per message; the follower's
	// consensus verifies each digest against it and fatals on mismatch.
	nodeConfig.Feed.Input = broadcastclient.DefaultTestConfig
	nodeConfig.Feed.Input.URL = []string{fmt.Sprintf("ws://%s/feed", env.L2.Consensus.BroadcastServer.ListenerAddr())}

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
	stopWatcher := startFatalWatcher(ctx, t, fatalCh)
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
