// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/solgen/go/mocks_legacy_gen"
	"github.com/offchainlabs/nitro/solgen/go/yulgen"
	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/validator/server_common"
)

func TestChainConfigForSpec(t *testing.T) {
	if cc := chainConfigForSpec(Spec{}); cc.ArbitrumChainParams.InitialArbOSVersion != defaultArbOSVersion() {
		t.Fatalf("unset ArbOS: got %d, want default %d", cc.ArbitrumChainParams.InitialArbOSVersion, defaultArbOSVersion())
	}
	if cc := chainConfigForSpec(Spec{ArbOSVersion: containers.Some(params.ArbosVersion_40)}); cc.ArbitrumChainParams.InitialArbOSVersion != params.ArbosVersion_40 {
		t.Fatalf("pinned ArbOS: got %d, want 40", cc.ArbitrumChainParams.InitialArbOSVersion)
	}
}

func TestChainConfigHookCannotChangeArbOS(t *testing.T) {
	tb := &recordingT{}
	o := overrides{ChainConfig: []func(*params.ChainConfig){func(c *params.ChainConfig) {
		c.ArbitrumChainParams.InitialArbOSVersion = params.ArbosVersion_40
	}}}
	runIsolated(func() { chainConfigFor(tb, Spec{}, o) })
	if tb.errCount() != 1 || !strings.Contains(tb.errors[0], "declare the version with WithArbOS") {
		t.Fatalf("got errors %q, want one naming WithArbOS", tb.errors)
	}
}

func TestNewL2InfoFundsGenesisAccounts(t *testing.T) {
	balance := big.NewInt(1e18)
	b := newBuilder()
	WithGenesisAccount("Sender", balance)(b)
	WithGenesisAccount("Receiver", big.NewInt(0))(b)
	// Changing the caller's balance after registration must not change the genesis allocation.
	balance.SetUint64(1)
	var sawSender bool
	WithInitDataOverride(func(d *statetransfer.ArbosInitializationInfo) {
		for _, a := range d.Accounts {
			sawSender = sawSender || a.EthBalance.Cmp(big.NewInt(1e18)) == 0
		}
	})(b)

	info := newL2Info(t, chainConfigForSpec(Spec{}), b.initDataOverrides)
	want := map[string]*big.Int{"Sender": big.NewInt(1e18), "Receiver": big.NewInt(0)}
	for name, bal := range want {
		addr := info.GetAddress(name)
		i := slices.IndexFunc(info.ArbInitData.Accounts, func(a statetransfer.AccountInitializationInfo) bool { return a.Addr == addr })
		if i < 0 {
			t.Fatalf("%s is not in the genesis allocation", name)
		}
		if got := info.ArbInitData.Accounts[i].EthBalance; got.Cmp(bal) != 0 {
			t.Fatalf("%s genesis balance = %v, want %v", name, got, bal)
		}
	}
	if !sawSender {
		t.Fatal("an InitData override registered after WithGenesisAccount did not see its account")
	}
}

func TestStackConfigForSpec(t *testing.T) {
	def := stackConfigForSpec(t, Spec{})
	if def.HTTPHost != "" || def.WSHost != "" {
		t.Fatalf("hosts must stay unset without ExposeRPC: %q %q", def.HTTPHost, def.WSHost)
	}
	engine := DBEnginePebble
	if def.DBEngine == string(engine) {
		engine = DBEngineLevelDB
	}
	if got := stackConfigForSpec(t, Spec{DBEngine: containers.Some(engine)}).DBEngine; got != string(engine) {
		t.Fatalf("pinned db engine: got %q, want %q", got, engine)
	}
	rpc := stackConfigForSpec(t, Spec{ExposeRPC: true})
	if rpc.HTTPHost != "127.0.0.1" || rpc.WSHost != "127.0.0.1" {
		t.Fatalf("ExposeRPC hosts: got %q %q", rpc.HTTPHost, rpc.WSHost)
	}
}

func TestRollbackGuard(t *testing.T) {
	var ran int
	var rb rollbackGuard
	rb.stage(func() { ran++ })
	rb.run() // uncommitted → fires
	if ran != 1 {
		t.Fatalf("uncommitted run should fire once, got %d", ran)
	}
	rb.commit()
	rb.run() // committed → quiet
	if ran != 1 {
		t.Fatalf("committed run must not fire, got %d", ran)
	}
	var empty rollbackGuard
	empty.run() // no stage → no panic
}

func TestFatalWatcherCancelsEnv(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ctxDone    bool
		err        error
		wantReport bool
	}{
		{"live fatal", false, errors.New("boom"), true},
		{"ctx error at shutdown", true, context.Canceled, false},
		{"ctx error while live", false, context.DeadlineExceeded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancelCtx := context.WithCancel(context.Background())
			defer cancelCtx()
			if tc.ctxDone {
				cancelCtx()
			}
			tb := &recordingT{}
			e := newEnv(tb, context.Background(), Spec{})
			fatalCh := make(chan error, 1)
			fatalCh <- tc.err
			startFatalWatcher(ctx, e, fatalCh)()
			if canceled := e.Ctx.Err() != nil; canceled != tc.wantReport {
				t.Fatalf("env.Ctx canceled = %v, want %v", canceled, tc.wantReport)
			}
			wantErrs := 0
			if tc.wantReport {
				wantErrs = 1
			}
			if tb.errCount() != wantErrs {
				t.Fatalf("recorded %d errors, want %d", tb.errCount(), wantErrs)
			}
		})
	}
}

func TestFatalWatcherSilentAfterAbandon(t *testing.T) {
	tb := &recordingT{}
	e := newEnv(tb, context.Background(), Spec{})
	e.abandon()
	fatalCh := make(chan error, 1)
	fatalCh <- errors.New("boom")
	startFatalWatcher(context.Background(), e, fatalCh)()
	if tb.errCount() != 0 {
		t.Fatalf("a fatal after abandon reached t: %v", tb.errors)
	}
}

func TestNamedModuleRoot(t *testing.T) {
	root := common.HexToHash("0xc10c")
	dir := t.TempDir()
	writeMachine := func(name string, r common.Hash) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "module-root.txt"), []byte(r.Hex()+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeMachine(root.Hex(), root)
	writeMachine("named", root)
	writeMachine("unserved", common.HexToHash("0x02"))
	if err := os.Symlink(root.Hex(), filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	locator, err := server_common.NewMachineLocator(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"named", "linked", root.Hex()} {
		if got, err := namedModuleRoot(locator, name); err != nil || got != root {
			t.Errorf("namedModuleRoot(%q) = %s, %v; want %s", name, got, err, root)
		}
	}
	for _, name := range []string{"missing", "unserved"} {
		if _, err := namedModuleRoot(locator, name); err == nil {
			t.Errorf("namedModuleRoot(%q) succeeded, want an error", name)
		}
	}
}

func TestApplyHooksRunsSharedHooksFirst(t *testing.T) {
	e := newEnv(t, context.Background(), Spec{Name: "Hooked"})
	c := newNodeConfig(t, Spec{}, arbnode.ConfigDefaultL1NonSequencerTest(), nil)
	shared := []func(*NodeConfig, *Env){func(c *NodeConfig, got *Env) {
		if got.Spec.Name != "Hooked" {
			t.Error("a WithNodeConfig hook got another Env")
		}
		c.Exec.RPC.RPCGasCap = 1
	}}
	own := []func(*NodeConfig, *Env){func(c *NodeConfig, _ *Env) {
		if c.Exec.RPC.RPCGasCap != 1 {
			t.Error("a node's Config hook ran before the WithNodeConfig hooks")
		}
		c.Exec.RPC.RPCGasCap = 2
	}}
	if err := applyHooks(c, e, "node", nil, shared, own); err != nil {
		t.Fatal(err)
	}
	if c.Exec.RPC.RPCGasCap != 2 {
		t.Fatalf("RPCGasCap = %d, want the node's own hook to win", c.Exec.RPC.RPCGasCap)
	}
}

func TestSequencerFeedsFollowersWithoutAParentChain(t *testing.T) {
	ov := overrides{Followers: []nodeSpec{{}}}
	for _, parentChain := range []bool{false, true} {
		spec := Spec{parentChain: parentChain}
		cfg, _ := configureSequencer(t, newEnv(t, context.Background(), spec), spec, ov, arbnode.ConfigDefaultL2Test(), nil)
		if cfg.Node.Feed.Output.Enable == parentChain {
			t.Errorf("with parentChain %v, the sequencer's feed output is %v", parentChain, cfg.Node.Feed.Output.Enable)
		}
	}
}

func TestSequencerConfigReachesOnlyTheSequencer(t *testing.T) {
	var reached []string
	mark := func(name string) []func(*NodeConfig, *Env) {
		return []func(*NodeConfig, *Env){func(*NodeConfig, *Env) { reached = append(reached, name) }}
	}
	ov := overrides{Sequencer: nodeSpec{config: mark("sequencer")}, Followers: []nodeSpec{{config: mark("follower")}}}
	configureSequencer(t, newEnv(t, context.Background(), Spec{}), Spec{}, ov, arbnode.ConfigDefaultL2Test(), nil)
	if !slices.Equal(reached, []string{"sequencer"}) {
		t.Fatalf("configuring the sequencer ran %v, want only its own hook", reached)
	}
}

func TestRestartRejectsTheSequencerOfFeedFollowers(t *testing.T) {
	e := newEnv(t, context.Background(), Spec{})
	seq := &L2Handle{ChainHandle: ChainHandle{e: e, name: "l2"}, boot: &nodeBoot{stackCfg: &node.Config{DBEngine: "pebble"}}}
	e.L2, e.L2Followers = seq, []*L2Handle{{}}
	if seq.restartable() == nil {
		t.Fatal("Restart allowed on the sequencer that feeds followers without a parent chain")
	}
	e.Spec.parentChain = true
	if err := seq.restartable(); err != nil {
		t.Fatalf("Restart refused with a parent chain: %v", err)
	}
}

// deployStubInbox deploys a bridge and a SequencerInboxStub holding the init
// message, and returns their addresses.
func deployStubInbox(s *PreBuildEnv) chaininfo.RollupAddresses {
	l1 := s.L1
	opts := l1.Info.GetDefaultTransactOpts("RollupOwner", s.Ctx)
	bridgeAddr, tx, bridge, err := mocks_legacy_gen.DeployBridgeUnproxied(&opts, l1.Client)
	l1.Succeeds(tx, err)
	reader4844, tx, _, err := yulgen.DeployReader4844(&opts, l1.Client)
	l1.Succeeds(tx, err)
	timeBounds := mocks_legacy_gen.ISequencerInboxMaxTimeVariation{
		DelayBlocks:   big.NewInt(10000),
		FutureBlocks:  big.NewInt(10000),
		DelaySeconds:  big.NewInt(10000),
		FutureSeconds: big.NewInt(10000),
	}
	inboxAddr, tx, inbox, err := mocks_legacy_gen.DeploySequencerInboxStub(&opts, l1.Client, bridgeAddr,
		l1.Info.GetAddress("Sequencer"), timeBounds, big.NewInt(117964), reader4844, false)
	l1.Succeeds(tx, err)
	l1.Succeeds(bridge.SetSequencerInbox(&opts, inboxAddr))
	l1.Succeeds(bridge.SetDelayedInbox(&opts, inboxAddr, true))
	l1.Succeeds(inbox.AddInitMessage(&opts, chainConfigForSpec(s.Spec).ChainID))
	return chaininfo.RollupAddresses{Bridge: bridgeAddr, SequencerInbox: inboxAddr}
}

func TestNodeConfigRollupPointsOnlyItsOwnNodeAtAPreBuiltInbox(t *testing.T) {
	stub := NewPreBuild(deployStubInbox)
	readStub := func(c *NodeConfig, env *Env) {
		c.Rollup.Bridge = stub.Get(env).Bridge
		c.Rollup.SequencerInbox = stub.Get(env).SequencerInbox
	}
	runOne(t, preBuildItem(func(env *Env) {
		stubInbox, deployedInbox := stub.Get(env).SequencerInbox, env.L1.Info.GetAddress("SequencerInbox")
		env.Equal(stubInbox, env.L2.consensus.DeployInfo.SequencerInbox, "sequencer's inbox")
		env.Equal(deployedInbox, env.Followers()[0].consensus.DeployInfo.SequencerInbox, "plain follower's inbox")
		env.Equal(stubInbox, env.Followers()[1].consensus.DeployInfo.SequencerInbox, "stub follower's inbox")
	}, WithL1(), WithPreBuild(stub),
		WithSequencer(Config(readStub)),
		WithFollower(),
		WithFollower(Config(readStub))))
}

func TestDeployRollupGivesAFollowerItsOwnRollup(t *testing.T) {
	second := NewPreBuild(DeployRollup)
	readSecond := func(c *NodeConfig, env *Env) {
		rollup := second.Get(env)
		c.Rollup = &rollup
	}
	runOne(t, preBuildItem(func(env *Env) {
		rollup, follower := second.Get(env), env.Followers()[0]
		env.Equal(rollup.SequencerInbox, follower.Consensus.DeployInfo.SequencerInbox, "follower's inbox")
		env.True(rollup.Rollup != env.L2.Consensus.DeployInfo.Rollup, "second rollup reuses the run's address")
		env.Equal(env.L2.Consensus.DeployInfo.SequencerInbox, env.L1.Info.GetAddress("SequencerInbox"), "L1 info's inbox")
		env.WaitForL1State("follower reads the second rollup's init message", func() bool {
			count, err := follower.Consensus.InboxTracker.GetDelayedCount()
			env.Require(err)
			return count > 0
		})
	}, WithL1(), WithPreBuild(second), WithFollower(Config(readSecond))))
}

func TestStakingNodesTakeAccountsInNodeOrder(t *testing.T) {
	b := newBuilder()
	b.name = "X"
	WithFollower(Stakes())(b)
	WithFollower()(b)
	WithFollower(Stakes())(b)
	WithSequencer(Stakes())(b)
	b.validate()
	it := expandMatrix(b, scheduleParams{})[0]

	var got []string
	for _, fp := range followersFor(it.overrides) {
		account := ""
		if fp.spec.stakes {
			account = stakerAccount(fp.stakerIndex)
		}
		got = append(got, account)
	}
	if want := []string{"Validator2", "", "Validator3"}; !slices.Equal(got, want) {
		t.Fatalf("follower accounts = %q, want %q", got, want)
	}
	accounts := l1AccountsFor(it.Spec)
	for _, acct := range []string{"Validator", "Validator2", "Validator3"} {
		if !slices.Contains(accounts, acct) {
			t.Errorf("l1AccountsFor = %q, missing %s", accounts, acct)
		}
	}
	if slices.Contains(accounts, "Validator4") {
		t.Errorf("l1AccountsFor = %q, funds more stakers than declared", accounts)
	}
}

func TestSafeConfirmsOwnsEveryStakerAndItsExtraOwners(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want []string
	}{
		{"validator", []TestOption{WithStakingValidation(), WithFastConfirmation(ValidatorConfirms())}, []string{"Validator"}},
		{"Safe of two stakers", []TestOption{WithStakingValidation(), WithSafeFastConfirmation()}, []string{"Validator", "Validator2"}},
		{"Safe without quorum", []TestOption{WithStakingValidation(), WithSafeFastConfirmationWithoutQuorum()}, []string{"Validator", "Validator2"}},
		{"Safe with a staking sequencer", []TestOption{WithSequencer(Stakes()), WithFollower(Stakes()), WithFastConfirmation(SafeConfirms(2))},
			[]string{"Validator", "Validator2", "Validator3", "Validator4"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			b.name = "X"
			Compose(c.opts...)(b)
			b.validate()
			spec := expandMatrix(b, scheduleParams{})[0].Spec
			var got []string
			for i := range stakerAccounts(spec) {
				got = append(got, stakerAccount(i))
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("Safe owners = %q, want %q", got, c.want)
			}
			if funded := l1AccountsFor(spec); !slices.Equal(funded[len(funded)-len(c.want)+1:], c.want[1:]) {
				t.Fatalf("l1AccountsFor = %q, want the owners past Validator funded", funded)
			}
		})
	}
}

func TestOnlyAConfirmingStakerFastConfirms(t *testing.T) {
	for _, tc := range []struct {
		confirmer FastConfirmer
		want      []bool
	}{
		{ValidatorConfirms(), []bool{true, false}},
		{SafeConfirms(0), []bool{true, true}},
	} {
		spec := Spec{stakers: 2, fastConfirm: containers.Some(tc.confirmer)}
		for i, want := range tc.want {
			if got := fastConfirms(spec, i); got != want {
				t.Errorf("%+v: staker %d fast-confirms = %v, want %v", tc.confirmer, i, got, want)
			}
		}
	}
	if fastConfirms(Spec{stakers: 1}, 0) {
		t.Error("a staker fast-confirms with no fast confirmer")
	}
}

func TestSafeFastConfirmationAddsOnlyAResolver(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []TestOption
		want []string
	}{
		{"alone", []TestOption{WithSafeFastConfirmation()}, []string{"ResolveNodes"}},
		{"beside a staking follower", []TestOption{WithStakingValidation(), WithSafeFastConfirmation()}, []string{"MakeNodes", "ResolveNodes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuilder()
			b.name = "X"
			Compose(tc.opts...)(b)
			b.validate()
			var got []string
			for i, f := range b.followers {
				c := &NodeConfig{Node: arbnode.ConfigDefaultL1NonSequencerTest()}
				enableStaker(c, Spec{}, followerName("follower", i), i)
				for _, hook := range f.config {
					hook(c, nil)
				}
				got = append(got, c.Node.Staker.Strategy)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("staker strategies = %q, want %q", got, tc.want)
			}
		})
	}
}
