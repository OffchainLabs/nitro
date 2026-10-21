// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/solgen/go/mocks_legacy_gen"
	"github.com/offchainlabs/nitro/solgen/go/yulgen"
	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/util/containers"
)

func TestChainConfigForSpec(t *testing.T) {
	if cc := chainConfigForSpec(Spec{}); cc.ArbitrumChainParams.InitialArbOSVersion != defaultArbOSVersion() {
		t.Fatalf("unset ArbOS: got %d, want default %d", cc.ArbitrumChainParams.InitialArbOSVersion, defaultArbOSVersion())
	}
	if cc := chainConfigForSpec(Spec{ArbOSVersion: containers.Some(params.ArbosVersion_40)}); cc.ArbitrumChainParams.InitialArbOSVersion != params.ArbosVersion_40 {
		t.Fatalf("pinned ArbOS: got %d, want 40", cc.ArbitrumChainParams.InitialArbOSVersion)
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

func TestConfigureNodeRunsStepsInOrder(t *testing.T) {
	var order []string
	e := newEnv(t, context.Background(), Spec{Name: "Hooked"})
	ov := overrides{NodeConfig: []func(*NodeConfig, *Env){func(c *NodeConfig, got *Env) {
		order = append(order, "WithNodeConfig")
		if c.Exec.Sequencer.Enable {
			t.Error("a WithNodeConfig hook ran before the node's roles")
		}
		if got.Spec.Name != "Hooked" {
			t.Error("a WithNodeConfig hook got another Env")
		}
		c.Exec.RPC.RPCGasCap = 1
	}}}
	ns := nodeSpec{config: []func(*NodeConfig, *Env){func(c *NodeConfig, _ *Env) {
		order = append(order, "Config")
		if c.Exec.RPC.RPCGasCap != 1 {
			t.Error("a node's Config hook ran before the WithNodeConfig hooks")
		}
		c.Exec.RPC.RPCGasCap = 2
	}}}
	configureNode(t, e, Spec{}, ov, ns, arbnode.ConfigDefaultL1NonSequencerTest(), nil, func(c *NodeConfig) {
		order = append(order, "roles")
		c.Exec.Sequencer.Enable = false
	}, func(c *NodeConfig) {
		order = append(order, "afterHooks")
		if c.Exec.RPC.RPCGasCap != 2 {
			t.Error("afterHooks ran before the node's Config hooks")
		}
	})
	if want := []string{"roles", "WithNodeConfig", "Config", "afterHooks"}; !slices.Equal(order, want) {
		t.Fatalf("order %v, want %v", order, want)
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
		env.Equal(stubInbox, env.L2.Consensus.DeployInfo.SequencerInbox, "sequencer's inbox")
		env.Equal(deployedInbox, env.Followers()[0].Consensus.DeployInfo.SequencerInbox, "plain follower's inbox")
		env.Equal(stubInbox, env.Followers()[1].Consensus.DeployInfo.SequencerInbox, "stub follower's inbox")
	}, WithL1(), WithPreBuild(stub),
		WithSequencer(Config(readStub)),
		WithFollower(),
		WithFollower(Config(readStub))))
}
