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

// buildMultiNodeStack builds a sequencer stack plus a non-sequencer follower.
// Under TopologyStakingValidation the follower also runs block validation and a staker.
func buildMultiNodeStack(t *testing.T, ctx context.Context, spec Spec, overrides overrides) (*Env, func()) {
	t.Helper()

	env, seqCleanup := buildL1L2Node(t, ctx, spec, overrides)
	var cleanups []func()
	teardown := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
		seqCleanup()
	}
	// Tear down the sequencer+L1 if the follower build fails (Goexit).
	var rb rollbackGuard
	rb.stage(teardown)
	defer rb.run()

	for _, fp := range followersFor(spec) {
		follower := buildFollowerNode(t, ctx, spec, overrides, env, fp)
		cleanups = append(cleanups, follower.Stop)
		env.L2Followers = append(env.L2Followers, follower)
	}

	rb.commit()
	return env, teardown
}

// followerParams names one staking follower: its node name, its L1 validator
// account, and its strategy. A Safe fast-confirmer has to own that account.
type followerParams struct {
	name             string
	validatorAccount string
	strategy         string
}

// followersFor lists the followers a topology builds. Only the Safe variant
// needs a second staker. Its ResolveNodes strategy confirms assertions without
// posting any of its own.
func followersFor(spec Spec) []followerParams {
	primary := followerParams{name: "follower", validatorAccount: "Validator", strategy: "MakeNodes"}
	if spec.FastConfirm != FastConfirmSafe {
		return []followerParams{primary}
	}
	return []followerParams{
		primary,
		{name: "follower-2", validatorAccount: "Validator2", strategy: "ResolveNodes"},
	}
}

// buildFollowerNode spins a non-sequencer L2 reusing the sequencer's L1 setup.
// Under TopologyStakingValidation it also runs block validation and a staker.
func buildFollowerNode(t *testing.T, ctx context.Context, spec Spec, overrides overrides, env *Env, fp followerParams) *L2Handle {
	t.Helper()

	if spec.FollowerExec != "" {
		return buildExternalFollowerNode(t, ctx, spec, overrides, env)
	}

	overrides.Exec = slices.Concat(overrides.Exec, overrides.FollowerExec)
	nodeConfig, chainConfig, execCfg, stackCfg := seedConfigs(t, spec, overrides, arbnode.ConfigDefaultL1NonSequencerTest())
	// The follower must not sequence its own txs; with ForwardingTarget "null"
	// sends to it fail loudly instead of silently forking the chain.
	execCfg.Sequencer.Enable = false

	var validatorTxOpts *bind.TransactOpts
	if spec.Topology == TopologyStakingValidation {
		mustEnableValidation(t, execCfg, nodeConfig, "staker requires wasm machines")
		nodeConfig.Staker.Enable = true
		nodeConfig.Staker.Strategy = fp.strategy
		tuneBoldStakerForSimulatedL1(nodeConfig, spec.FastConfirm != FastConfirmOff, fp.name)
		opts := env.L1.Info.GetDefaultTransactOpts(fp.validatorAccount, ctx)
		validatorTxOpts = &opts
	}

	var rb rollbackGuard
	defer rb.run()

	seqTxOpts, dataSigner := sequencerCredentials(ctx, env.L1.Info)
	h := &L2Handle{
		ChainHandle: ChainHandle{Info: env.L2.Info, e: env, name: fp.name},
		boot: &nodeBoot{
			t: t, ctx: ctx,
			nodeCfg: nodeConfig, execCfg: execCfg, stackCfg: stackCfg, chainCfg: chainConfig, arbOSInit: spec.arbOSInit,
			initData: env.L2.boot.initData, initMsg: env.L1.initMsg, l1Client: env.L1.Client, addresses: env.L2.boot.addresses,
			validatorTxOpts: validatorTxOpts, posterTxOpts: seqTxOpts, dataSigner: dataSigner,
			blobReader: env.L1.blobReader, wasmRoot: env.L1.wasmRoot,
		},
	}
	bootNode(&rb, h, nil)

	rb.commit()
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

	nodeConfig, chainConfig, _, stackCfg := seedConfigs(t, spec, overrides, arbnode.ConfigDefaultL1NonSequencerTest())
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
		newParentChain(t, ctx, env.L1.Client, nodeConfig))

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
