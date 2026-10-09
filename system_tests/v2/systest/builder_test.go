// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"errors"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/rollupgen"
	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/util/containers"
)

var errClone = errors.New("clone probe")

func TestDerivedName(t *testing.T) {
	tests := []struct {
		name string
		fn   Scenario
		want string
	}{
		{name: "testRun stripped", fn: testRunFoo, want: "Foo"},
		{name: "no prefix, uppercase first", fn: fooBody, want: "FooBody"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := derivedName(tt.fn)
			if got != tt.want {
				t.Fatalf("derivedName: got %q, want %q", got, tt.want)
			}
		})
	}
}

func testRunFoo(*Env) {}

func TestDerivedNamePanicsOnClosure(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("derivedName must panic on a factory closure")
		}
	}()
	factory := func() Scenario { return func(*Env) {} }
	derivedName(factory())
}

func fooBody(*Env) {}

func TestShouldSkip(t *testing.T) {
	tests := []struct {
		name         string
		setup        func(*builder)
		sp           scheduleParams
		wantReason   string
		wantOptedOut bool
	}{
		{
			name:       "no constraints",
			setup:      func(*builder) {},
			sp:         scheduleParams{},
			wantReason: "",
		},
		{
			name: "pin conflicts with params pin",
			setup: func(b *builder) {
				b.arbOS = containers.Some(params.ArbosVersion_31)
			},
			sp:         scheduleParams{ArbOS: containers.Some(params.ArbosVersion_40)},
			wantReason: "ArbOS 31 conflicts with ArbOS pin 40",
		},
		{
			name: "state scheme pin conflicts with params pin",
			setup: func(b *builder) {
				b.stateScheme = containers.Some(StateSchemePath)
			},
			sp:         scheduleParams{StateScheme: containers.Some(StateSchemeHash)},
			wantReason: `state scheme "path" conflicts with state scheme pin "hash"`,
		},
		{
			name: "db engine pin conflicts with params pin",
			setup: func(b *builder) {
				b.dbEngine = containers.Some(DBEngineLevelDB)
			},
			sp:         scheduleParams{DBEngine: containers.Some(DBEnginePebble)},
			wantReason: `db engine "leveldb" conflicts with db engine pin "pebble"`,
		},
		{
			name: "env default scheme not a conflict",
			setup: func(b *builder) {
				b.stateScheme = containers.Some(StateSchemePath)
			},
			sp:         scheduleParams{DefaultStateScheme: containers.Some(StateSchemeHash)},
			wantReason: "",
		},
		{
			name: "SkipOnStateSchemes matches env default",
			setup: func(b *builder) {
				b.skipStateSchemes = []StateScheme{StateSchemePath}
			},
			sp:           scheduleParams{DefaultStateScheme: containers.Some(StateSchemePath)},
			wantReason:   `incompatible with state scheme "path"`,
			wantOptedOut: true,
		},
		{
			name: "below MinArbOS",
			setup: func(b *builder) {
				b.arbOS = containers.Some(params.ArbosVersion_20)
				b.minArbOS = params.ArbosVersion_30
			},
			sp:         scheduleParams{},
			wantReason: "requires ArbOS>=30, got 20",
		},
		{
			name: "incompatible state scheme",
			setup: func(b *builder) {
				b.stateScheme = containers.Some(StateSchemePath)
				b.skipStateSchemes = []StateScheme{StateSchemePath}
			},
			sp:           scheduleParams{},
			wantReason:   `incompatible with state scheme "path"`,
			wantOptedOut: true,
		},
		{
			name: "above MaxArbOS",
			setup: func(b *builder) {
				b.arbOS = containers.Some(params.ArbosVersion_50)
				b.maxArbOS = params.ArbosVersion_40
			},
			sp:         scheduleParams{},
			wantReason: "requires ArbOS<=40, got 50",
		},
		{
			name: "category not enabled",
			setup: func(b *builder) {
				b.category = "challenge"
			},
			sp:         scheduleParams{Categories: map[string]bool{"default": true}},
			wantReason: `category "challenge" not enabled`,
		},
		{
			name: "multi-entry skipStateSchemes matches second",
			setup: func(b *builder) {
				b.stateScheme = containers.Some(StateSchemeHash)
				b.skipStateSchemes = []StateScheme{StateSchemePath, StateSchemeHash}
			},
			sp:           scheduleParams{},
			wantReason:   `incompatible with state scheme "hash"`,
			wantOptedOut: true,
		},
		{
			name: "conflict beside an opt-out is reported, still opted out",
			setup: func(b *builder) {
				b.skipStateSchemes = []StateScheme{StateSchemeHash}
				b.arbOS = containers.Some(params.ArbosVersion_20)
				b.minArbOS = params.ArbosVersion_30
			},
			sp:           scheduleParams{DefaultStateScheme: containers.Some(StateSchemeHash)},
			wantReason:   "requires ArbOS>=30, got 20",
			wantOptedOut: true,
		},
		{
			name: "quarantined test in a disabled category reports the category",
			setup: func(b *builder) {
				b.name = "OrderingFlaky"
				b.category = "challenge"
			},
			sp:           scheduleParams{Categories: map[string]bool{"default": true}, Quarantine: quarantineSkip},
			wantReason:   `category "challenge" not enabled`,
			wantOptedOut: true,
		},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			c.setup(b)
			got, optedOut := b.shouldSkip(c.sp)
			if got != c.wantReason || optedOut != c.wantOptedOut {
				t.Fatalf("got %q opted out %v, want %q opted out %v", got, optedOut, c.wantReason, c.wantOptedOut)
			}
		})
	}
}

func TestOverridesRegisterOnBuilder(t *testing.T) {
	b := newBuilder()
	WithExecConfigOverride(func(*gethexec.Config) {})(b)
	WithNodeConfigOverride(func(*arbnode.Config) {})(b)
	WithStackConfigOverride(func(*node.Config) {})(b)
	WithChainConfigOverride(func(*params.ChainConfig) {})(b)
	WithRollupConfigOverride(func(*rollupgen.Config) {})(b)
	if got := len(b.execOverrides); got != 1 {
		t.Errorf("execOverrides: got %d, want 1", got)
	}
	if got := len(b.nodeOverrides); got != 1 {
		t.Errorf("nodeOverrides: got %d, want 1", got)
	}
	if got := len(b.stackOverrides); got != 1 {
		t.Errorf("stackOverrides: got %d, want 1", got)
	}
	if got := len(b.chainConfigOverrides); got != 1 {
		t.Errorf("chainConfigOverrides: got %d, want 1", got)
	}
	if got := len(b.rollupConfigOverrides); got != 1 {
		t.Errorf("rollupConfigOverrides: got %d, want 1", got)
	}
}

func TestValidateRejectsRollupConfigOverrideWithoutParentChain(t *testing.T) {
	mustPanic(t, "WithRollupConfigOverride requires a parent chain", func() {
		b := newBuilder()
		WithRollupConfigOverride(func(*rollupgen.Config) {})(b)
		b.validate()
	})
}

func TestValidateRejectsMinAboveMax(t *testing.T) {
	mustPanic(t, "MinArbOS(40) > MaxArbOS(30)", func() {
		b := newBuilder()
		MinArbOS(params.ArbosVersion_40)(b)
		MaxArbOS(params.ArbosVersion_30)(b)
		b.validate()
	})
}

func TestValidateAllowsValidArbOSRange(t *testing.T) {
	b := newBuilder()
	MinArbOS(params.ArbosVersion_30)(b)
	MaxArbOS(params.ArbosVersion_40)(b)
	b.validate() // must not panic
}

func TestValidateRejectsFollowersWithoutFollowerTopology(t *testing.T) {
	mustPanic(t, "only WithMultiNode and WithStakingValidation declare followers", func() {
		b := newBuilder()
		WithL1()(b)
		b.followers = append(b.followers, followerSpec{})
		b.validate()
	})
	mustPanic(t, "only WithMultiNode and WithStakingValidation declare followers", func() {
		b := newBuilder()
		b.topology = TopologyMultiNode
		b.validate()
	})
}

func TestFreezeCarriesNameAndCategory(t *testing.T) {
	b := newBuilder()
	b.name = "Carry"
	WithCategory("challenge")(b)
	spec := b.freeze("arbos40/path")
	if spec.Name != "Carry/arbos40/path" {
		t.Fatalf("Spec.Name = %q, want %q", spec.Name, "Carry/arbos40/path")
	}
	if spec.Category != "challenge" {
		t.Fatalf("Spec.Category = %q, want %q", spec.Category, "challenge")
	}
}

func TestCloneIsIndependent(t *testing.T) {
	hookA := func(*Env) error { return nil }
	hookB := func(*Env) error { return errClone }
	b := newBuilder()
	WithPostHook(hookA)(b)
	SkipOnStateSchemes(StateSchemeHash)(b)
	WithNodeConfigOverride(func(*arbnode.Config) {})(b)
	WithExecConfigOverride(func(*gethexec.Config) {})(b)
	WithStackConfigOverride(func(*node.Config) {})(b)
	WithInitDataOverride(func(*statetransfer.ArbosInitializationInfo) {})(b)
	WithChainConfigOverride(func(*params.ChainConfig) {})(b)
	MatrixArbOS(params.ArbosVersion_20, params.ArbosVersion_30)(b)

	c := b.clone()
	if len(c.dims) != 0 {
		t.Fatalf("clone must drop dims, got %d", len(c.dims))
	}
	if len(b.dims) != 1 {
		t.Fatalf("original dims must survive the clone, got %d", len(b.dims))
	}
	c.skipStateSchemes[0] = StateSchemePath
	if b.skipStateSchemes[0] != StateSchemeHash {
		t.Fatal("clone shares the skipStateSchemes backing array with the original")
	}
	c.postHooks[0] = hookB
	if reflect.ValueOf(b.postHooks[0]).Pointer() != reflect.ValueOf(hookA).Pointer() {
		t.Fatal("clone shares the postHooks backing array with the original")
	}
}
