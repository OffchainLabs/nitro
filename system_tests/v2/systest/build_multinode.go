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
	arbtest "github.com/offchainlabs/nitro/system_tests"
	testenv "github.com/offchainlabs/nitro/util/testhelpers/env"
)

// buildMultiNodeStack builds a sequencer stack plus its followers.
// Under TopologyStakingValidation the follower also runs block validation and a staker.
func buildMultiNodeStack(t *testing.T, ctx context.Context, spec Spec, overrides overrides) (*Env, func()) {
	t.Helper()

	env, seqCleanup := buildL1L2Node(t, ctx, spec, overrides)
	cleanup := func() {
		for _, f := range slices.Backward(env.L2Followers) {
			f.stopNode()
		}
		seqCleanup()
	}
	// Tear down what was built if a later follower's build fails (Goexit).
	rb := rollbackGuard{e: env}
	rb.stage(cleanup)
	defer rb.run()

	for _, fp := range followersFor(spec, overrides.Followers) {
		env.L2Followers = append(env.L2Followers, buildFollowerNode(t, ctx, spec, overrides, env, env.L1.Info, env.L2, fp))
	}

	rb.commit()
	return env, cleanup
}

// followerParams is one follower to build. Its validatorAccount and strategy
// apply only when stakes is set. A Safe fast-confirmer has to own the validatorAccount.
type followerParams struct {
	name             string
	external         bool
	stakes           bool
	validatorAccount string
	strategy         string
	spec             followerSpec
}

// followersFor lists the declared followers plus, under FastConfirmSafe, a second
// staker whose ResolveNodes strategy confirms assertions without posting any of
// its own.
func followersFor(spec Spec, declared []followerSpec) []followerParams {
	var out []followerParams
	for _, fs := range declared {
		out = append(out, followerParams{validatorAccount: "Validator", strategy: "MakeNodes", spec: fs})
	}
	if spec.FastConfirm == FastConfirmSafe {
		out = append(out, followerParams{validatorAccount: "Validator2", strategy: "ResolveNodes", spec: followerSpec{validates: true}})
	}
	for i := range out {
		out[i].name = followerName("follower", i)
		out[i].external = spec.FollowerExec != ""
		out[i].stakes = spec.Topology == TopologyStakingValidation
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
// parent chain, whose accounts are parentInfo. It stakes when fp.stakes is set.
func buildFollowerNode(t *testing.T, ctx context.Context, spec Spec, overrides overrides, env *Env, parentInfo *arbtest.BlockchainTestInfo, seq *L2Handle, fp followerParams) *L2Handle {
	t.Helper()

	if fp.external {
		return buildExternalFollowerNode(t, ctx, spec, overrides, env)
	}

	baseNodeConfig := arbnode.ConfigDefaultL1NonSequencerTest()
	if fp.spec.sequences {
		baseNodeConfig = arbnode.ConfigDefaultL1Test()
	}
	nodeConfig, _, execCfg, stackCfg := seedConfigs(t, spec, overrides, baseNodeConfig)
	if fp.spec.sequences {
		// The sequencer's batch poster already signs with the same L1 key.
		nodeConfig.BatchPoster.Enable = false
	} else {
		// ForwardingTarget "null" makes sends to a non-sequencing follower fail loudly instead of
		// silently forking the chain.
		execCfg.Sequencer.Enable = false
	}

	for _, f := range fp.spec.exec {
		f(execCfg, env)
	}
	if fp.spec.validates {
		mustEnableValidation(t, spec.validator.Unwrap(), execCfg, nodeConfig, spec.ChainTipRecorder, "follower validation requires wasm machines")
	}
	var validatorTxOpts *bind.TransactOpts
	if fp.stakes {
		nodeConfig.Staker.Enable = true
		nodeConfig.Staker.Strategy = fp.strategy
		tuneBoldStakerForSimulatedL1(nodeConfig, spec.FastConfirm != FastConfirmOff, fp.name)
		opts := parentInfo.GetDefaultTransactOpts(fp.validatorAccount, ctx)
		validatorTxOpts = &opts
	}
	for _, f := range fp.spec.node {
		f(nodeConfig, env)
	}
	if fp.spec.sequences && overrides.coordinator != nil {
		overrides.coordinator.join(env, nodeConfig, fp.name)
	}
	for _, f := range fp.spec.stack {
		f(stackCfg, env)
	}

	seqTxOpts, dataSigner := sequencerCredentials(ctx, parentInfo)
	h := &L2Handle{
		ChainHandle: ChainHandle{Info: seq.Info, e: env, name: fp.name},
		boot: &nodeBoot{
			t: t, ctx: ctx,
			nodeCfg: nodeConfig, execCfg: execCfg, stackCfg: stackCfg, chainCfg: seq.boot.chainCfg, arbOSInit: seq.boot.arbOSInit,
			initData: seq.boot.initData, initMsg: seq.boot.initMsg, l1Client: seq.boot.l1Client, addresses: seq.boot.addresses,
			validatorTxOpts: validatorTxOpts, posterTxOpts: seqTxOpts, dataSigner: dataSigner,
			blobReader: seq.boot.blobReader, wasmRoot: seq.boot.wasmRoot, execClientOnly: fp.spec.execClientOnly,
		},
	}
	bootNode(h)
	return h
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
		env.L1.Client, env.L2.Consensus.DeployInfo, nil, nil, nil, fatalCh, env.L2.boot.blobReader, env.L2.boot.wasmRoot,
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
	rb.stage(h.stopNode)
	rb.commit()
	return h
}
