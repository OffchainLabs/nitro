// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/util/containers"
)

func TestWithValidationStampsBuilder(t *testing.T) {
	b := newBuilder()
	WithL1()(b)
	WithValidation()(b)
	b.validate()
	if !b.validation {
		t.Error("validation not set")
	}
	if got := b.freeze("").Topology; got != TopologyL1L2 {
		t.Errorf("topology = %v, want TopologyL1L2", got)
	}
	if w := b.weight(); w != weightMax {
		t.Errorf("weight = %d, want weightMax (%d)", w, weightMax)
	}
	if hooks := expandedHooks(t, b); len(hooks) != 1 {
		t.Errorf("postHooks = %d, want 1 (validateToHead)", len(hooks))
	}
}

func TestValidatorPoolStartsEachKindOnce(t *testing.T) {
	started := map[validatorKind]int{}
	p := &validatorPool{start: func(_ context.Context, kind validatorKind) (*valnodeHandle, error) {
		started[kind]++
		return &valnodeHandle{wsURL: "ws://" + kind.String()}, nil
	}}
	for range 2 {
		url, err := p.endpoint(validatorJIT)
		if err != nil || url != "ws://jit" {
			t.Fatalf("endpoint(jit) = %q, %v", url, err)
		}
	}
	if started[validatorArbitrator] != 0 {
		t.Fatal("a JIT-only run started the arbitrator valnode")
	}
	url, err := p.endpoint(validatorArbitrator)
	if err != nil || url != "ws://arbitrator" {
		t.Fatalf("endpoint(arbitrator) = %q, %v", url, err)
	}
	if started[validatorJIT] != 1 || started[validatorArbitrator] != 1 {
		t.Fatalf("starts = %v, want one per kind", started)
	}
}

// expandedHooks returns the post-hooks of b's first matrix cell, failing unless
// validateToHead runs first.
func expandedHooks(t *testing.T, b *builder) []Hook {
	t.Helper()
	hooks := expandMatrix(b, scheduleParams{})[0].PostHooks
	if len(hooks) == 0 || reflect.ValueOf(hooks[0]).Pointer() != reflect.ValueOf(validateToHead).Pointer() {
		t.Fatal("validateToHead is not the first post-hook")
	}
	return hooks
}

func TestValidateToHead(t *testing.T) {
	// An unwired block validator is a hard error, never a silent pass.
	if err := validateToHead(&Env{}); err == nil {
		t.Error("nil validator: want error, got nil")
	}
}

func TestFollowerValidatesAddsOneHook(t *testing.T) {
	for name, opts := range map[string][]TestOption{
		"follower only":            {WithMultiNode(FollowerValidates())},
		"two validating followers": {WithMultiNode(FollowerValidates()), WithMultiNode(FollowerValidates())},
		"WithValidation first":     {WithValidation(), WithMultiNode(FollowerValidates())},
		"WithValidation last":      {WithMultiNode(FollowerValidates()), WithValidation()},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBuilder()
			for _, o := range opts {
				o(b)
			}
			b.validate()
			if hooks := expandedHooks(t, b); len(hooks) != 1 {
				t.Fatalf("postHooks = %d, want 1 (validateToHead)", len(hooks))
			}
			if b.weight() != weightMax {
				t.Fatalf("weight = %d, want weightMax (%d)", b.weight(), weightMax)
			}
		})
	}
}

func TestVerifyStakedIsTopologyGated(t *testing.T) {
	// Only the staking-validation topology stakes; elsewhere the hook no-ops.
	if err := verifyStaked(&Env{Spec: Spec{Topology: TopologyMultiNode}}); err != nil {
		t.Errorf("non-staking topology: want nil, got %v", err)
	}
}

func TestHasUsefulTx(t *testing.T) {
	mkBlock := func(txs ...*types.Transaction) *types.Block {
		return types.NewBlock(&types.Header{}, &types.Body{Transactions: txs}, nil, trie.NewStackTrie(nil))
	}
	internal := types.NewTx(&types.ArbitrumInternalTx{ChainId: big.NewInt(1)})
	useful := types.NewTx(&types.LegacyTx{})

	if hasUsefulTx(mkBlock()) {
		t.Fatal("empty block must not count as useful")
	}
	if hasUsefulTx(mkBlock(internal)) {
		t.Fatal("internal-tx-only block must not count as useful")
	}
	if !hasUsefulTx(mkBlock(internal, useful)) {
		t.Fatal("block with a non-internal tx must count as useful")
	}
}

func TestConfigureValidationRejectsConflictingScheme(t *testing.T) {
	execCfg := &gethexec.Config{}
	execCfg.Caching.StateScheme = "path"
	nodeCfg := &arbnode.Config{}
	if err := configureValidation(execCfg, nodeCfg, "ws://unused"); err == nil {
		t.Fatal("want error on a conflicting state-scheme override, got nil")
	}
}

func TestConfigureValidationRejectsEmptyServerConfigs(t *testing.T) {
	if err := configureValidation(&gethexec.Config{}, &arbnode.Config{}, "ws://unused"); err == nil {
		t.Fatal("want error when ValidationServerConfigs is empty, got nil")
	}
}

func TestConfigureValidationSetsUpNode(t *testing.T) {
	execCfg := &gethexec.Config{}
	nodeCfg := arbnode.ConfigDefaultL1Test()
	if err := configureValidation(execCfg, nodeCfg, "ws://valnode"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !execCfg.Caching.Archive {
		t.Error("Caching.Archive not set")
	}
	if execCfg.Caching.StateScheme != string(validationScheme) {
		t.Errorf("StateScheme = %q, want %q", execCfg.Caching.StateScheme, validationScheme)
	}
	if !nodeCfg.BlockValidator.Enable {
		t.Error("BlockValidator.Enable not set")
	}
	if url := nodeCfg.BlockValidator.ValidationServerConfigs[0].URL; url != "ws://valnode" {
		t.Errorf("ValidationServerConfigs[0].URL = %q, want ws://valnode", url)
	}
}

func TestValidationSchemePinConflictPanics(t *testing.T) {
	mustPanic(t, "validation requires hash", func() {
		b := newBuilder()
		WithL1()(b)
		WithStateScheme(StateSchemePath)(b)
		WithValidation()(b)
		b.validate()
	})
}

func TestValidationOptionPanics(t *testing.T) {
	mustPanic(t, "WithValidation applied twice", func() {
		b := newBuilder()
		WithValidation()(b)
		WithValidation()(b)
	})
	mustPanic(t, "requires a parent chain", func() {
		b := newBuilder()
		WithValidation()(b)
		b.validate()
	})
}

func TestArbitratorValidationStampsSpec(t *testing.T) {
	b := newBuilder()
	WithArbitratorValidation()(b)
	WithL1()(b)
	WithValidation()(b)
	b.validate()
	if got := b.freeze("").validator; got != validatorArbitrator {
		t.Errorf("validator = %v, want arbitrator", got)
	}
	jit := newBuilder()
	WithL1()(jit)
	WithValidation()(jit)
	if got := jit.freeze("").validator; got != validatorJIT {
		t.Errorf("default validator = %v, want jit", got)
	}
}

func TestArbitratorValidationOptionPanics(t *testing.T) {
	mustPanic(t, "WithArbitratorValidation applied twice", func() {
		b := newBuilder()
		WithArbitratorValidation()(b)
		WithArbitratorValidation()(b)
	})
	mustPanic(t, "WithArbitratorValidation requires WithValidation", func() {
		b := newBuilder()
		WithL1()(b)
		WithArbitratorValidation()(b)
		b.validate()
	})
	mustPanic(t, "conflicts with WithStakingValidation", func() {
		b := newBuilder()
		WithStakingValidation()(b)
		WithArbitratorValidation()(b)
		b.validate()
	})
}

func TestValidationTopologyOrderIndependent(t *testing.T) {
	for name, opts := range map[string][]TestOption{
		"validation first": {WithValidation(), WithMultiNode()},
		"topology first":   {WithMultiNode(), WithValidation()},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBuilder()
			for _, o := range opts {
				o(b)
			}
			b.validate()
			if got := b.freeze("").Topology; got != TopologyMultiNode {
				t.Fatalf("topology = %v, want TopologyMultiNode", got)
			}
		})
	}
}

func TestShouldSkipValidation(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(*builder)
		sp         scheduleParams
		wantReason string
	}{
		{
			name: "validation on resolved path cell",
			setup: func(b *builder) {
				b.validation = true
				b.stateScheme = containers.Some(StateSchemePath)
			},
			sp:         scheduleParams{},
			wantReason: "validation requires hash state scheme",
		},
		{
			name: "validation on env-default path",
			setup: func(b *builder) {
				b.validation = true
			},
			sp:         scheduleParams{DefaultStateScheme: containers.Some(StateSchemePath)},
			wantReason: "validation requires hash state scheme",
		},
		{
			name: "staking-validation on forced path scheme",
			setup: func(b *builder) {
				WithStakingValidation()(b)
			},
			sp:         scheduleParams{StateScheme: containers.Some(StateSchemePath)},
			wantReason: "validation requires hash state scheme",
		},
		{
			name: "staking-validation on env-default path",
			setup: func(b *builder) {
				WithStakingValidation()(b)
			},
			sp:         scheduleParams{DefaultStateScheme: containers.Some(StateSchemePath)},
			wantReason: "validation requires hash state scheme",
		},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			c.setup(b)
			got := b.shouldSkip(c.sp)
			if got != c.wantReason {
				t.Fatalf("got %q, want %q", got, c.wantReason)
			}
		})
	}
}

func TestMatrixPathCellDeclinesValidation(t *testing.T) {
	b := newBuilder()
	b.name = "M"
	MatrixStateScheme(StateSchemeHash, StateSchemePath)(b)
	WithValidation()(b)
	dims := b.dims
	clone := b.clone()
	clone.dims = dims

	out := expandMatrix(clone, scheduleParams{})
	if len(out) != 2 {
		t.Fatalf("got %d cells, want 2", len(out))
	}
	for _, cell := range out {
		switch cell.Spec.StateScheme.Unwrap() {
		case StateSchemeHash:
			if cell.SkipReason != "" {
				t.Fatalf("hash cell skipped: %q", cell.SkipReason)
			}
			if !cell.Spec.Validate {
				t.Fatal("hash cell lost validation")
			}
		case StateSchemePath:
			if cell.SkipReason != "validation requires hash state scheme" {
				t.Fatalf("path cell: SkipReason = %q, want validation-requires-hash", cell.SkipReason)
			}
		default:
			t.Fatalf("unexpected cell scheme %q", cell.Spec.StateScheme.Unwrap())
		}
	}
}

func TestStakingValidationSchemePinConflictPanics(t *testing.T) {
	mustPanic(t, "validation requires hash", func() {
		b := newBuilder()
		WithStateScheme(StateSchemePath)(b)
		WithStakingValidation()(b)
		b.validate()
	})
}

func TestStakingValidationTopology(t *testing.T) {
	b := newBuilder()
	WithStakingValidation()(b)
	if b.topology != TopologyStakingValidation {
		t.Fatalf("topology = %v, want TopologyStakingValidation", b.topology)
	}
	if w := b.weight(); w != weightMax {
		t.Fatalf("weight = %d, want weightMax (%d)", w, weightMax)
	}
	if hooks := expandedHooks(t, b); len(hooks) != 2 {
		t.Fatalf("postHooks = %d, want 2 (validateToHead, verifyStaked)", len(hooks))
	}

	// WithValidation must not downgrade a higher topology.
	WithValidation()(b)
	if b.topology != TopologyStakingValidation {
		t.Fatalf("WithValidation downgraded topology to %v", b.topology)
	}
	if hooks := expandedHooks(t, b); len(hooks) != 2 {
		t.Fatalf("postHooks with WithValidation = %d, want 2 (validateToHead, verifyStaked)", len(hooks))
	}
}

func TestFollowerValidatesRejectsExecutionClientOnly(t *testing.T) {
	mustPanic(t, "FollowerValidates conflicts with FollowerExecutionClientOnly", func() {
		b := newBuilder()
		WithMultiNode(FollowerValidates(), FollowerExecutionClientOnly())(b)
		b.validate()
	})
}

func TestStakingValidationTopologyConflicts(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want string
	}{
		{"WithStakingValidation twice", []TestOption{WithStakingValidation(), WithStakingValidation()}, "WithStakingValidation applied twice"},
		{"WithMultiNode then WithStakingValidation", []TestOption{WithMultiNode(), WithStakingValidation()}, "conflicts with another topology"},
		{"WithStakingValidation then WithMultiNode", []TestOption{WithStakingValidation(), WithMultiNode()}, "conflicts with another topology"},
		{"WithStakingValidation then WithL1", []TestOption{WithStakingValidation(), WithL1()}, "conflicts with another topology"},
		{"WithL1 then WithStakingValidation", []TestOption{WithL1(), WithStakingValidation()}, "conflicts with another topology"},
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

func TestValidationHooksRejectAStoppedNode(t *testing.T) {
	stopped := &L2Handle{ChainHandle: ChainHandle{name: "follower"}}
	e := &Env{Spec: Spec{Topology: TopologyStakingValidation}, L2: &L2Handle{stop: func() {}}, L2Followers: []*L2Handle{stopped}}
	for name, hook := range map[string]Hook{"validateToHead": validateToHead, "verifyStaked": verifyStaked} {
		if err := hook(e); err == nil || !strings.Contains(err.Error(), "left follower stopped") {
			t.Errorf("%s = %v, want the stopped-node error", name, err)
		}
	}
}
