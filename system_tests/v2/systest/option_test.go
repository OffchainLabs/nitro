// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"log/slog"
	"maps"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/util/containers"
)

func TestDoublePinPanics(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want string
	}{
		{"WithArbOS twice", []TestOption{WithArbOS(params.ArbosVersion_30), WithArbOS(params.ArbosVersion_40)}, "WithArbOS applied twice"},
		{"WithStateScheme twice", []TestOption{WithStateScheme(StateSchemeHash), WithStateScheme(StateSchemePath)}, "WithStateScheme applied twice"},
		{"WithDBEngine twice", []TestOption{WithDBEngine(DBEnginePebble), WithDBEngine(DBEngineLevelDB)}, "WithDBEngine applied twice"},
		{"WithDA twice", []TestOption{WithDA(DAOnchain), WithDA(DAAnyTrust)}, "WithDA applied twice"},
		{"Named twice", []TestOption{Named("A"), Named("B")}, "Named applied twice"},
		{"WithExclusive twice", []TestOption{WithExclusive(), WithExclusive()}, "WithExclusive applied twice"},
		{"WithLogCapture twice", []TestOption{WithLogCapture(slog.LevelInfo), WithLogCapture(slog.LevelInfo)}, "WithLogCapture applied twice"},
		{"RequireFork with two forks across WithL1 calls", []TestOption{WithL1(RequireFork(forks.Amsterdam)), WithL1(RequireFork(forks.Osaka))}, "RequireFork(osaka) conflicts with RequireFork(amsterdam)"},
		{"RequireFork with two forks in one WithL1", []TestOption{WithL1(RequireFork(forks.Amsterdam), RequireFork(forks.Osaka))}, "RequireFork(osaka) conflicts with RequireFork(amsterdam)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mustPanic(t, c.want, func() {
				b := newBuilder()
				for _, o := range c.opts {
					o(b)
				}
			})
		})
	}
}

func TestWithTimeoutCarriesToSpec(t *testing.T) {
	b := newBuilder()
	if got := b.freeze("").Timeout; got != 0 {
		t.Fatalf("default Spec.Timeout = %v, want 0 (scheduleParams default applies)", got)
	}
	WithTimeout(3 * time.Second)(b)
	if got := b.freeze("").Timeout; got != 3*time.Second {
		t.Fatalf("Spec.Timeout = %v, want 3s", got)
	}
}

func TestDoubleAppliedSilentOptionsNowPanic(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want string
	}{
		{"WithCategory twice", []TestOption{WithCategory("a"), WithCategory("b")}, "WithCategory applied twice"},
		{"WithCategory empty", []TestOption{WithCategory("")}, "the default category is implicit"},
		{"WithCategory default", []TestOption{WithCategory("default")}, "the default category is implicit"},
		{"MinArbOS twice", []TestOption{MinArbOS(params.ArbosVersion_30), MinArbOS(params.ArbosVersion_40)}, "MinArbOS applied twice"},
		{"MaxArbOS twice", []TestOption{MaxArbOS(params.ArbosVersion_30), MaxArbOS(params.ArbosVersion_40)}, "MaxArbOS applied twice"},
		{"WithArbOS above MaxDebug", []TestOption{WithArbOS(params.MaxDebugArbosVersionSupported + 1)}, "is above MaxDebugArbosVersionSupported"},
		{"MinArbOS above MaxDebug", []TestOption{MinArbOS(params.MaxDebugArbosVersionSupported + 1)}, "is above MaxDebugArbosVersionSupported"},
		{"WithTimeout twice", []TestOption{WithTimeout(time.Second), WithTimeout(2 * time.Second)}, "WithTimeout applied twice"},
		{"WithArbOSInit twice", []TestOption{WithArbOSInit(params.ArbOSInit{}), WithArbOSInit(params.ArbOSInit{})}, "WithArbOSInit applied twice"},
		{"WithoutChainOwner twice", []TestOption{WithoutChainOwner(), WithoutChainOwner()}, "WithoutChainOwner applied twice"},
		{"MinArbOS zero", []TestOption{MinArbOS(0)}, "MinArbOS version must be positive"},
		{"MaxArbOS zero", []TestOption{MaxArbOS(0)}, "MaxArbOS version must be positive"},
		{"UpgradesArbOS twice", []TestOption{UpgradesArbOS(params.ArbosVersion_60), UpgradesArbOS(params.ArbosVersion_61)}, "UpgradesArbOS applied twice"},
		{"UpgradesArbOS zero", []TestOption{UpgradesArbOS(0)}, "UpgradesArbOS version must be positive"},
		{"UpgradesArbOS above MaxDebug", []TestOption{UpgradesArbOS(params.MaxDebugArbosVersionSupported + 1)}, "is above MaxDebugArbosVersionSupported"},
		{"Named empty", []TestOption{Named("")}, "must be non-empty"},
		{"Named with slash", []TestOption{Named("Foo/arbos30")}, "must not contain '/'"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mustPanic(t, c.want, func() {
				b := newBuilder()
				for _, o := range c.opts {
					o(b)
				}
			})
		})
	}
}

func TestSkipOnStateSchemesSkipsMatchingPin(t *testing.T) {
	b := newBuilder()
	SkipOnStateSchemes(StateSchemePath)(b)
	if got, optedOut := b.shouldSkip(scheduleParams{StateScheme: containers.Some(StateSchemePath)}); got != `incompatible with state scheme "path"` || !optedOut {
		t.Fatalf("matching scheme pin: got %q, opted out %v, want an opted-out skip", got, optedOut)
	}
	if got, _ := b.shouldSkip(scheduleParams{StateScheme: containers.Some(StateSchemeHash)}); got != "" {
		t.Fatalf("non-matching scheme pin must not skip, got %q", got)
	}
}

func TestWithExclusiveReachesSpec(t *testing.T) {
	b := newBuilder()
	if b.freeze("").Exclusive {
		t.Fatal("a test without WithExclusive must not be exclusive")
	}
	WithExclusive()(b)
	if !b.freeze("").Exclusive {
		t.Fatal("WithExclusive must reach Spec.Exclusive")
	}
}

func TestWithLogCaptureImpliesExclusive(t *testing.T) {
	for _, opts := range [][]TestOption{{WithLogCapture(slog.LevelWarn)}, {WithLogCapture(slog.LevelWarn), WithExclusive()}} {
		b := newBuilder()
		for _, o := range opts {
			o(b)
		}
		spec := b.freeze("")
		if spec.LogCapture.IsNone() || spec.LogCapture.Unwrap() != slog.LevelWarn || !spec.Exclusive {
			t.Errorf("%d options: LogCapture=%v (set %v) Exclusive=%v, want WARN and true", len(opts), spec.LogCapture.UnwrapOr(0), spec.LogCapture.IsSome(), spec.Exclusive)
		}
	}
}

func TestSkipOnRace(t *testing.T) {
	b := newBuilder()
	SkipOnRace()(b)
	saved := raceEnabled
	defer func() { raceEnabled = saved }()
	raceEnabled = true
	if got, optedOut := b.shouldSkip(scheduleParams{}); got != "skipped under -race" || !optedOut {
		t.Fatalf("race build: got %q, opted out %v, want an opted-out race skip", got, optedOut)
	}
	raceEnabled = false
	if got, _ := b.shouldSkip(scheduleParams{}); got != "" {
		t.Fatalf("non-race build must not skip, got %q", got)
	}
}

func TestOptionsCarryToSpec(t *testing.T) {
	b := newBuilder()
	WithArbOSInit(params.ArbOSInit{TransactionFilteringEnabled: true})(b)
	WithoutChainOwner()(b)
	WithRPCEndpoints()(b)
	WithL1(OverHTTP())(b)
	WithModuleRoot("mel")(b)
	spec := b.freeze("")
	if spec.arbOSInit == nil || !spec.arbOSInit.TransactionFilteringEnabled {
		t.Fatalf("Spec.arbOSInit = %+v, want WithArbOSInit's value", spec.arbOSInit)
	}
	if !spec.SkipChainOwner {
		t.Fatal("WithoutChainOwner did not set Spec.SkipChainOwner")
	}
	if !spec.ExposeRPC {
		t.Fatal("WithRPCEndpoints did not set Spec.ExposeRPC")
	}
	if !spec.l1HTTP {
		t.Fatal("OverHTTP did not set Spec.l1HTTP")
	}
	if spec.moduleRoot != "mel" {
		t.Fatalf("Spec.moduleRoot = %q, want mel", spec.moduleRoot)
	}
}

func TestWithInitDataOverrideAccumulates(t *testing.T) {
	b := newBuilder()
	WithInitDataOverride(func(*statetransfer.ArbosInitializationInfo) {})(b)
	WithInitDataOverride(func(*statetransfer.ArbosInitializationInfo) {})(b)
	if got := len(b.initDataOverrides); got != 2 {
		t.Fatalf("initDataOverrides: got %d, want 2", got)
	}
}

func TestComposeAppliesAllOptions(t *testing.T) {
	preset := Compose(WithCategory("challenge"), WithL1())
	b := newBuilder()
	preset(b)
	if b.category != "challenge" {
		t.Fatalf("category = %q, want challenge", b.category)
	}
	if b.topology() != TopologyL1L2 {
		t.Fatalf("topology = %v, want TopologyL1L2", b.topology())
	}
}

func TestWithRestartableNode(t *testing.T) {
	t.Run("alone", func(t *testing.T) {
		b := newBuilder()
		WithRestartableNode()(b)
		if b.dbEngine.IsNone() || b.dbEngine.Unwrap() != DBEnginePebble {
			t.Fatalf("dbEngine = %v, want %q", b.dbEngine, DBEnginePebble)
		}
		if !b.skipExternalFollower {
			t.Fatal("WithRestartableNode did not set skipExternalFollower")
		}
	})
	cases := []struct {
		name  string
		first TestOption
		want  string
	}{
		{"after WithDBEngine", WithDBEngine(DBEnginePebble), "WithDBEngine applied twice"},
		{"after MatrixDBEngine", MatrixDBEngine(DBEnginePebble, DBEngineLevelDB), "conflicts with MatrixDBEngine"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mustPanic(t, c.want, func() {
				b := newBuilder()
				c.first(b)
				WithRestartableNode()(b)
			})
		})
	}
}

func TestOptionValueValidation(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want string
	}{
		{"WithStateScheme invalid", []TestOption{WithStateScheme("bogus")}, "WithStateScheme invalid"},
		{"SkipOnStateSchemes invalid", []TestOption{SkipOnStateSchemes("bogus")}, "SkipOnStateSchemes invalid"},
		{"WithDBEngine invalid", []TestOption{WithDBEngine("rocksdb")}, "WithDBEngine invalid"},
		{"WithDA invalid", []TestOption{WithDA("bogus")}, "WithDA invalid"},
		{"WithTimeout zero", []TestOption{WithTimeout(0)}, "must be positive"},
		{"WithTimeout negative", []TestOption{WithTimeout(-time.Second)}, "must be positive"},
		{"WithGenesisAccount empty", []TestOption{WithGenesisAccount("", common.Big1)}, "name must be non-empty and not Owner or Faucet"},
		{"WithGenesisAccount Owner", []TestOption{WithGenesisAccount("Owner", common.Big1)}, "name must be non-empty and not Owner or Faucet"},
		{"WithGenesisAccount Faucet", []TestOption{WithGenesisAccount("Faucet", common.Big1)}, "name must be non-empty and not Owner or Faucet"},
		{"WithGenesisAccount nil balance", []TestOption{WithGenesisAccount("A", nil)}, "balance must be non-negative"},
		{"WithGenesisAccount negative balance", []TestOption{WithGenesisAccount("A", big.NewInt(-1))}, "balance must be non-negative"},
		{"WithModuleRoot empty", []TestOption{WithModuleRoot("")}, "WithModuleRoot machine must be non-empty"},
		{"WithModuleRoot twice", []TestOption{WithModuleRoot("a"), WithModuleRoot("b")}, "WithModuleRoot applied twice"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mustPanic(t, c.want, func() {
				b := newBuilder()
				for _, o := range c.opts {
					o(b)
				}
			})
		})
	}
}

func TestWithL1(t *testing.T) {
	// Default builder is L2-only and freezes to TopologyL2Only.
	base := newBuilder()
	if base.topology() != TopologyL2Only {
		t.Fatalf("default topology = %v, want TopologyL2Only", base.topology())
	}

	b := newBuilder()
	WithL1()(b)
	if b.topology() != TopologyL1L2 {
		t.Fatalf("topology = %v, want TopologyL1L2", b.topology())
	}
	if w := b.weight(); w != weightMedium {
		t.Fatalf("weight = %d, want weightMedium (%d)", w, weightMedium)
	}
	if spec := b.freeze(""); spec.Topology != TopologyL1L2 {
		t.Fatalf("frozen Spec.Topology = %v, want TopologyL1L2", spec.Topology)
	}
}

func TestTopologyOptionsCombine(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want Topology
	}{
		{"WithL1 twice", []TestOption{WithL1(), WithL1()}, TopologyL1L2},
		{"WithL1 then WithFollower", []TestOption{WithL1(), WithFollower()}, TopologyMultiNode},
		{"WithFollower then WithL1", []TestOption{WithFollower(), WithL1()}, TopologyMultiNode},
		{"a staking follower then WithL1", []TestOption{WithFollower(Stakes()), WithL1()}, TopologyMultiNode},
		{"WithL1 then a staking follower", []TestOption{WithL1(), WithFollower(Stakes())}, TopologyMultiNode},
		{"a staking sequencer", []TestOption{WithSequencer(Stakes())}, TopologyL1L2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			for _, o := range c.opts {
				o(b)
			}
			b.validate()
			if got := b.topology(); got != c.want {
				t.Fatalf("topology = %v, want %v", got, c.want)
			}
		})
	}
}

func TestParentChainOptionsAddTheParentChain(t *testing.T) {
	cases := []struct {
		name string
		opt  TestOption
	}{
		{"WithModuleRoot", WithModuleRoot("mel")},
		{"WithRollupConfigOverride", WithRollupConfigOverride(func(*rollupgen.Config) {})},
		{"a validating sequencer", WithSequencer(Validates())},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			c.opt(b)
			b.validate()
			if got := b.topology(); got != TopologyL1L2 {
				t.Fatalf("topology = %v, want TopologyL1L2", got)
			}
		})
	}
}

func TestExpandMatrixCarriesTopology(t *testing.T) {
	for _, tc := range []struct {
		opt  TestOption
		want Topology
	}{
		{WithL1(), TopologyL1L2},
		{Compose(WithL1(), WithFollower()), TopologyMultiNode},
		{WithFollower(Stakes()), TopologyMultiNode},
	} {
		b := newBuilder()
		b.name = "X"
		tc.opt(b)
		MatrixArbOS(params.ArbosVersion_30, params.ArbosVersion_40)(b)
		out := expandMatrix(b, scheduleParams{})
		if len(out) != 2 {
			t.Fatalf("got %d cells, want 2", len(out))
		}
		for _, e := range out {
			if e.Spec.Topology != tc.want {
				t.Fatalf("cell %q topology = %v, want %v", e.Spec.Name, e.Spec.Topology, tc.want)
			}
		}
	}
}

func TestWithFollowerDeclaresEachFollower(t *testing.T) {
	b := newBuilder()
	b.name = "X"
	WithL1()(b)
	WithFollower(Config(func(*NodeConfig, *Env) {}))(b)
	if b.weight() != weightHeavy {
		t.Fatalf("one follower weighs %d, want weightHeavy (%d)", b.weight(), weightHeavy)
	}
	WithFollower(Config(func(*NodeConfig, *Env) {}))(b)
	if b.weight() != weightMax {
		t.Fatalf("two followers weigh %d, want weightMax (%d)", b.weight(), weightMax)
	}
	out := expandMatrix(b, scheduleParams{})
	if len(out) != 1 {
		t.Fatalf("got %d cells, want 1", len(out))
	}
	fs := out[0].overrides.Followers
	if len(fs) != 2 || len(fs[0].config) != 1 || len(fs[1].config) != 1 {
		t.Fatalf("followers not carried in declaration order: %+v", fs)
	}
}

func TestRequireForkSkipsOtherPresets(t *testing.T) {
	cases := []struct {
		name     string
		envFork  string
		wantSkip bool
	}{
		{"matching preset", "amsterdam", false},
		{"other preset", "osaka", true},
		{"unknown preset", "bogus", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("NITRO_TEST_L1_FORK", c.envFork)
			b := newBuilder()
			WithL1(RequireFork(forks.Amsterdam))(b)
			if got, optedOut := b.shouldSkip(scheduleParams{AllCategories: true}); (got != "") != c.wantSkip || optedOut {
				t.Fatalf("shouldSkip = %q, opted out %v, want a skip: %v, not opted out", got, optedOut, c.wantSkip)
			}
		})
	}
}

func TestWithL1Accumulates(t *testing.T) {
	t.Setenv("NITRO_TEST_L1_FORK", "osaka")
	b := newBuilder()
	WithL1(OverHTTP(), GenesisOverrides(map[string]any{"a": 1, "b": 2}))(b)
	WithL1(GenesisOverrides(map[string]any{"b": 3}), RequireFork(forks.Amsterdam))(b)
	WithL1(RequireFork(forks.Amsterdam))(b)
	spec := b.freeze("")
	if !spec.l1HTTP {
		t.Fatal("OverHTTP from the first WithL1 call was lost")
	}
	if want := map[string]any{"a": 1, "b": 3}; !maps.Equal(spec.l1GenesisOverrides, want) {
		t.Fatalf("genesis overrides = %v, want %v", spec.l1GenesisOverrides, want)
	}
	if got, _ := b.shouldSkip(scheduleParams{AllCategories: true}); got == "" {
		t.Fatal("RequireFork(Amsterdam) must skip the test on the osaka preset")
	}
}

func TestWithL1BesideARoleSetsItsParentChain(t *testing.T) {
	b := newBuilder()
	WithSequencer(Validates())(b)
	WithL1(OverHTTP())(b)
	b.validate()
	if got := b.topology(); got != TopologyL1L2 {
		t.Fatalf("topology = %v, want TopologyL1L2", got)
	}
	if !b.freeze("").l1HTTP {
		t.Fatal("OverHTTP beside Validates did not reach the parent chain")
	}
}

func TestWithL3WeighsEachL3Node(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want weight
	}{
		{"L1L2 and L3", []TestOption{WithL1(), WithL3()}, weightHeavy},
		{"L1L2, L3, and an L3 follower", []TestOption{WithL1(), WithL3(), WithL3Follower()}, weightMax},
		{"multi-node and L3", []TestOption{WithL1(), WithFollower(), WithL3()}, weightMax},
		{"L3 and two L3 followers", []TestOption{WithL1(), WithL3(), WithL3Follower(), WithL3Follower()}, weightMax},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			for _, o := range c.opts {
				o(b)
			}
			if got := b.weight(); got != c.want {
				t.Fatalf("weight = %d, want %d", got, c.want)
			}
		})
	}
}

func TestFollowerWeighsMoreWithParentChain(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want weight
	}{
		{"L2-only and a follower", []TestOption{WithFollower()}, weightMedium},
		{"L1L2 and a follower", []TestOption{WithL1(), WithFollower()}, weightHeavy},
		{"L2-only and two followers", []TestOption{WithFollower(), WithFollower()}, weightMax},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			for _, o := range c.opts {
				o(b)
			}
			if got := b.weight(); got != c.want {
				t.Fatalf("weight = %d, want %d", got, c.want)
			}
		})
	}
}

func TestWithL3FollowerReachesOverrides(t *testing.T) {
	b := newBuilder()
	b.name = "X"
	WithL1()(b)
	WithL3()(b)
	WithL3Follower(Config(func(*NodeConfig, *Env) {}))(b)
	out := expandMatrix(b, scheduleParams{})
	if len(out) != 1 {
		t.Fatalf("got %d cells, want 1", len(out))
	}
	if !out[0].Spec.L3 {
		t.Fatal("WithL3 must reach Spec.L3")
	}
	if fs := out[0].overrides.L3Followers; len(fs) != 1 || len(fs[0].config) != 1 {
		t.Fatalf("L3 followers not carried: %+v", fs)
	}
	if len(out[0].overrides.Followers) != 0 {
		t.Fatal("an L3 follower must not become an L2 follower")
	}
}

func TestWithL3RollupConfigOverrideReachesOnlyTheL3Rollup(t *testing.T) {
	b := newBuilder()
	b.name = "X"
	WithL1()(b)
	WithL3()(b)
	WithL3RollupConfigOverride(func(*rollupgen.Config) {})(b)
	o := expandMatrix(b, scheduleParams{})[0].overrides
	if len(o.L3RollupConfig) != 1 || len(o.RollupConfig) != 0 {
		t.Fatalf("got %d L3 and %d L2 rollup overrides, want 1 and 0", len(o.L3RollupConfig), len(o.RollupConfig))
	}
}

func TestWithL3Panics(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want string
	}{
		{"WithL3 twice", []TestOption{WithL1(), WithL3(), WithL3()}, "WithL3 applied twice"},
		{"no parent chain", []TestOption{WithL3()}, "WithL3 requires a parent chain"},
		{"follower without WithL3", []TestOption{WithL1(), WithL3Follower()}, "WithL3Follower requires WithL3"},
		{"L3 rollup override without WithL3", []TestOption{WithL1(), WithL3RollupConfigOverride(func(*rollupgen.Config) {})}, "WithL3RollupConfigOverride requires WithL3"},
		{"validating L3 follower", []TestOption{WithL1(), WithL3(), WithL3Follower(Validates())}, "WithL3Follower takes only"},
		{"sequencing L3 follower", []TestOption{WithL1(), WithL3(), WithL3Follower(Sequences())}, "WithL3Follower takes only"},
		{"execution-client-only L3 follower", []TestOption{WithL1(), WithL3(), WithL3Follower(ExecutionClientOnly())}, "WithL3Follower takes only"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mustPanic(t, c.want, func() {
				b := newBuilder()
				for _, o := range c.opts {
					o(b)
				}
				b.validate()
			})
		})
	}
}

func TestDAImpliesParentChain(t *testing.T) {
	for name, opt := range map[string]TestOption{"WithDA": WithDA(DAAnyTrust), "MatrixDA": MatrixDA(DAOnchain, DAAnyTrust)} {
		b := newBuilder()
		b.name = "X"
		opt(b)
		for _, cell := range expandMatrix(b, scheduleParams{}) {
			if cell.Spec.Topology != TopologyL1L2 {
				t.Errorf("%s: %s topology = %v, want TopologyL1L2", name, cell.Spec.Name, cell.Spec.Topology)
			}
		}
	}
	if got := newBuilder().freeze("").DA; got != DAOnchain {
		t.Errorf("unset DA: Spec.DA = %q, want %q", got, DAOnchain)
	}
}
