// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

// envWithBoot returns an env whose sequencer was built from a dev chain config at
// ArbOS 51 and an exec config on the path scheme.
func envWithBoot(t *testing.T) *Env {
	t.Helper()
	chainCfg := chaininfo.ArbitrumDevTestChainConfig()
	chainCfg.ArbitrumChainParams.InitialArbOSVersion = 51
	nodeCfg := arbnode.ConfigDefaultL2Test()
	if err := nodeCfg.Validate(); err != nil {
		t.Fatalf("validate node config: %v", err)
	}
	e := newEnv(t, context.Background(), Spec{})
	e.L2 = &L2Handle{
		ChainHandle: ChainHandle{e: e, name: "l2"},
		boot: &nodeBoot{
			chainCfg: chainCfg,
			nodeCfg:  nodeCfg,
			execCfg:  defaultExecConfig(t, containers.Some(StateSchemePath)),
			stackCfg: testhelpers.CreateStackConfigForTest(t.TempDir()),
		},
	}
	return e
}

func TestEnvRunAccessors(t *testing.T) {
	e := envWithBoot(t)
	if got := e.InitialArbOSVersion(); got != 51 {
		t.Errorf("InitialArbOSVersion = %d, want 51", got)
	}
	if got := e.StateScheme(); got != StateSchemePath {
		t.Errorf("StateScheme = %q, want %q", got, StateSchemePath)
	}
	got := e.ChainConfig()
	if diff := diffStructs("params.ChainConfig", *e.L2.boot.chainCfg, *got); diff != "" {
		t.Errorf("ChainConfig copy differs:\n%s", diff)
	}
	got.ArbitrumChainParams.InitialArbOSVersion = 60
	if e.InitialArbOSVersion() != 51 {
		t.Error("changing ChainConfig's result changed the run's config")
	}
}

func TestEnvValidatorKind(t *testing.T) {
	e := newEnv(t, context.Background(), Spec{validator: containers.Some(ValidatorArbitrator)})
	if got := e.ValidatorKind(); got != ValidatorArbitrator {
		t.Fatalf("ValidatorKind = %q, want %q", got, ValidatorArbitrator)
	}
	if errs := recordFailures(func(e *Env) { e.ValidatorKind() }); len(errs) != 1 || !strings.Contains(errs[0], "systest.Validates()") {
		t.Fatalf("failures = %q, want one naming Validates", errs)
	}
}

func TestL2HandleConfig(t *testing.T) {
	e := envWithBoot(t)
	boot := e.L2.boot
	boot.trieNoAsyncFlush = true
	boot.noHistoryIndexDelay = true
	got := e.L2.Config()
	if !got.TrieNoAsyncFlush || !got.NoHistoryIndexDelay {
		t.Errorf("Config dropped the blockchain flags: TrieNoAsyncFlush=%v NoHistoryIndexDelay=%v", got.TrieNoAsyncFlush, got.NoHistoryIndexDelay)
	}
	for name, pair := range map[string][2]any{
		"arbnode.Config":  {*boot.nodeCfg, *got.Node},
		"gethexec.Config": {*boot.execCfg, *got.Exec},
		"node.Config":     {*boot.stackCfg, *got.Stack},
	} {
		if diff := diffStructs(name, pair[0], pair[1]); diff != "" {
			t.Errorf("Config copy differs:\n%s", diff)
		}
	}
	got.Node.Feed.Output.Enable = !boot.nodeCfg.Feed.Output.Enable
	got.Exec.Caching.StateScheme = string(StateSchemeHash)
	got.Stack.DataDir = "elsewhere"
	if boot.nodeCfg.Feed.Output.Enable == got.Node.Feed.Output.Enable {
		t.Error("changing Config's Node changed the node's config")
	}
	if e.StateScheme() != StateSchemePath {
		t.Error("changing Config's Exec changed the node's config")
	}
	if boot.stackCfg.DataDir == "elsewhere" {
		t.Error("changing Config's Stack changed the node's config")
	}

	external := &L2Handle{ChainHandle: ChainHandle{name: "follower"}, externalCfg: &NodeConfig{
		Node: boot.nodeCfg, Stack: boot.stackCfg, Rollup: &chaininfo.RollupAddresses{Bridge: common.HexToAddress("0xb")},
	}}
	got = external.Config()
	if got.Exec != nil {
		t.Errorf("Config on an external follower has Exec %+v, want nil", got.Exec)
	}
	if diff := diffStructs("arbnode.Config", *boot.nodeCfg, *got.Node); diff != "" {
		t.Errorf("external Config's Node differs:\n%s", diff)
	}
	if diff := diffStructs("node.Config", *boot.stackCfg, *got.Stack); diff != "" {
		t.Errorf("external Config's Stack differs:\n%s", diff)
	}
	if *got.Rollup != *external.externalCfg.Rollup {
		t.Errorf("external Config's Rollup = %+v, want %+v", *got.Rollup, *external.externalCfg.Rollup)
	}
	got.Node.Feed.Output.Enable = !boot.nodeCfg.Feed.Output.Enable
	got.Stack.DataDir = "elsewhere"
	got.Rollup.Bridge = common.Address{}
	if boot.nodeCfg.Feed.Output.Enable == got.Node.Feed.Output.Enable || boot.stackCfg.DataDir == "elsewhere" || external.externalCfg.Rollup.Bridge == (common.Address{}) {
		t.Error("changing the external Config's copy changed the node's config")
	}
}

func TestL2HandleHTTPEndpoint(t *testing.T) {
	cfg := testhelpers.CreateStackConfigForTest(t.TempDir())
	cfg.HTTPHost = "127.0.0.1"
	stack, err := node.New(cfg)
	if err != nil {
		t.Fatalf("node.New: %v", err)
	}
	if err := stack.Start(); err != nil {
		t.Fatalf("start stack: %v", err)
	}
	t.Cleanup(func() { _ = stack.Close() })

	h := &L2Handle{ChainHandle: ChainHandle{e: newEnv(t, context.Background(), Spec{ExposeRPC: true}), name: "l2"}, stack: stack, boot: &nodeBoot{}}
	if got := h.HTTPEndpoint(); got != stack.HTTPEndpoint() || !strings.HasPrefix(got, "http://127.0.0.1:") {
		t.Fatalf("HTTPEndpoint = %q, want the stack's %q", got, stack.HTTPEndpoint())
	}

	external := &L2Handle{ChainHandle: ChainHandle{name: "follower"}, stack: stack}
	errs := recordFailures(func(e *Env) {
		e.Spec.ExposeRPC = true
		external.e = e
		external.HTTPEndpoint()
	})
	if len(errs) != 1 {
		t.Fatalf("HTTPEndpoint on an external follower recorded %q, want one failure", errs)
	}

	if errs := recordFailures(func(e *Env) { h.e = e; h.HTTPEndpoint() }); len(errs) != 1 || !strings.Contains(errs[0], "systest.WithRPCEndpoints()") {
		t.Fatalf("failures = %q, want one naming WithRPCEndpoints", errs)
	}
}

func TestL2HandleInternals(t *testing.T) {
	want := NodeInternals{Stack: &node.Node{}, Exec: &gethexec.ExecutionNode{}}
	consensus := &arbnode.Node{}
	h := &L2Handle{
		ChainHandle: ChainHandle{e: newEnv(t, context.Background(), Spec{}), name: "l2"},
		stack:       want.Stack, execNode: want.Exec, consensus: consensus, boot: &nodeBoot{},
	}
	if got := h.Internals(); got != want {
		t.Fatalf("Internals = %+v, want the handle's nodes %+v", got, want)
	}
	if h.Consensus() != consensus {
		t.Fatalf("Consensus = %p, want the handle's node %p", h.Consensus(), consensus)
	}

	external := &L2Handle{ChainHandle: ChainHandle{name: "follower"}, stack: want.Stack, consensus: consensus}
	errs := recordFailures(func(e *Env) { external.e = e; external.Internals() })
	if len(errs) != 1 || !strings.Contains(errs[0], "follower runs on an external execution client") {
		t.Fatalf("Internals on an external follower recorded %q, want one failure naming the follower", errs)
	}
}

func TestL2HandleFeedURLWithoutFeedOutputFails(t *testing.T) {
	h := &L2Handle{ChainHandle: ChainHandle{name: "l2"}, consensus: &arbnode.Node{}}
	if errs := recordFailures(func(e *Env) { h.e = e; h.FeedURL() }); len(errs) != 1 {
		t.Fatalf("FeedURL without feed output recorded %q, want one failure", errs)
	}
}

// arbSysAPI answers every eth_call as ArbSys.arbOSVersion does on ArbOS 51.
type arbSysAPI struct{}

func (arbSysAPI) Call(ctx context.Context, args json.RawMessage, blk *rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	return math.U256Bytes(big.NewInt(arbSysVersionOffset + 51)), nil
}

func TestL2HandleArbOSVersion(t *testing.T) {
	srv := rpc.NewServer()
	if err := srv.RegisterName("eth", arbSysAPI{}); err != nil {
		t.Fatalf("RegisterName: %v", err)
	}
	t.Cleanup(srv.Stop)
	client := ethclient.NewClient(rpc.DialInProc(srv))
	t.Cleanup(client.Close)
	h := &L2Handle{ChainHandle: ChainHandle{Client: client, e: newEnv(t, t.Context(), Spec{}), name: "l2"}}
	if got := h.ArbOSVersion(); got != 51 {
		t.Fatalf("ArbOSVersion = %d, want 51", got)
	}
}

func TestEnvNamesTheNodeAHookReadsBeforeItStarts(t *testing.T) {
	for _, tc := range []struct {
		name string
		read func(*Env)
		want string
	}{
		{"InitialArbOSVersion", func(e *Env) { e.InitialArbOSVersion() }, "env.L2 isn't built yet"},
		{"StateScheme", func(e *Env) { e.StateScheme() }, "env.L2 isn't built yet"},
		{"ChainConfig", func(e *Env) { e.ChainConfig() }, "env.L2 isn't built yet"},
		{"Follower", func(e *Env) { e.Follower() }, "follower isn't built yet"},
	} {
		errs := recordFailures(func(e *Env) {
			e.Spec.Topology = TopologyMultiNode
			e.setBuilding(true)
			tc.read(e)
		})
		if len(errs) != 1 || !strings.Contains(errs[0], tc.want) || !strings.Contains(errs[0], hookScope) {
			t.Errorf("%s during the build: failures = %q, want one saying %q", tc.name, errs, tc.want)
		}
	}
	if errs := recordFailures(func(e *Env) { e.Follower() }); len(errs) != 1 || !strings.Contains(errs[0], "systest.WithFollower()") {
		t.Errorf("Follower on a run without followers: failures = %q, want one naming WithFollower", errs)
	}
}

func TestEnvRunAccessorsReturnAfterTeardown(t *testing.T) {
	e := envWithBoot(t)
	e.dead = true
	returned := make(chan bool, 1)
	go func() {
		defer func() { returned <- false }()
		e.ChainConfig()
		returned <- true
	}()
	if !<-returned {
		t.Fatal("ChainConfig stopped its goroutine on a dead env whose sequencer exists")
	}
}
