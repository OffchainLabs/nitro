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
	if !b.sequencer.validates {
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
	started := map[ValidatorKind]int{}
	p := &validatorPool{
		start: func(_ context.Context, kind ValidatorKind) (*valnodeHandle, error) {
			started[kind]++
			return &valnodeHandle{wsURL: "ws://" + string(kind)}, nil
		},
		nodes: map[ValidatorKind]*valnodeHandle{},
	}
	for range 2 {
		url, err := p.endpoint(ValidatorJIT)
		if err != nil || url != "ws://jit" {
			t.Fatalf("endpoint(jit) = %q, %v", url, err)
		}
	}
	if started[ValidatorArbitrator] != 0 {
		t.Fatal("a JIT-only run started the arbitrator valnode")
	}
	url, err := p.endpoint(ValidatorArbitrator)
	if err != nil || url != "ws://arbitrator" {
		t.Fatalf("endpoint(arbitrator) = %q, %v", url, err)
	}
	if started[ValidatorJIT] != 1 || started[ValidatorArbitrator] != 1 {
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

func TestWaitForValidationNeedsABlockValidator(t *testing.T) {
	failures := recordFailures(func(e *Env) {
		(&L2Handle{ChainHandle: ChainHandle{e: e, name: "follower"}, Consensus: &arbnode.Node{}}).WaitForValidation()
	})
	if len(failures) != 1 || !strings.Contains(failures[0], "follower runs no block validator") {
		t.Fatalf("failures = %q, want one naming the missing block validator", failures)
	}
}

func TestValidateMessageNeedsAValnode(t *testing.T) {
	failures := recordFailures(func(e *Env) {
		(&L2Handle{ChainHandle: ChainHandle{e: e, name: "follower"}, Consensus: &arbnode.Node{}}).ValidateMessage(1)
	})
	if len(failures) != 1 || !strings.Contains(failures[0], "follower has no stateless validator") {
		t.Fatalf("failures = %q, want one naming the missing valnode", failures)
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

func TestConfigureValidationRejectsEmptyValidationServerConfigs(t *testing.T) {
	if err := configureValidation(&NodeConfig{Node: &arbnode.Config{}, Exec: &gethexec.Config{}}, "ws://unused", false, true); err == nil {
		t.Fatal("want error, got nil")
	}
}

func TestConfigureValidationOnRequestLeavesTheBlockValidatorOff(t *testing.T) {
	cfg := &NodeConfig{Node: arbnode.ConfigDefaultL1Test(), Exec: &gethexec.Config{RecordingDatabase: gethexec.DefaultBlockRecorderConfig}}
	if err := configureValidation(cfg, "ws://valnode", false, false); err != nil {
		t.Fatalf("configureValidation: %v", err)
	}
	if cfg.Node.BlockValidator.Enable {
		t.Error("BlockValidator.Enable set on a node that validates on request")
	}
	if got := cfg.Node.BlockValidator.ValidationServerConfigs[0].URL; got != "ws://valnode" {
		t.Errorf("valnode URL = %q, want ws://valnode", got)
	}
	if err := checkValidation(cfg, false, false); err != nil {
		t.Errorf("checkValidation on the untouched config: %v", err)
	}
	cfg.Node.BlockValidator.Enable = true
	if err := checkValidation(cfg, false, false); err == nil || !strings.Contains(err.Error(), "BlockValidator.Enable") {
		t.Errorf("checkValidation = %v, want the block validator error", err)
	}
}

func TestCheckValidationRejectsHookChanges(t *testing.T) {
	cases := []struct {
		name     string
		chainTip bool
		hook     func(*gethexec.Config)
	}{
		{"path scheme under the legacy recorder", false, func(c *gethexec.Config) { c.Caching.StateScheme = "path" }},
		{"chain-tip mode under the legacy recorder", false, func(c *gethexec.Config) { c.RecordingDatabase.Mode = gethexec.BlockRecorderModeChainTip }},
		{"recorder off", false, func(c *gethexec.Config) { c.RecordingDatabase.Mode = gethexec.BlockRecorderModeOff }},
		{"legacy mode under the chain-tip recorder", true, func(c *gethexec.Config) { c.RecordingDatabase.Mode = gethexec.BlockRecorderModeLegacy }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &NodeConfig{Node: arbnode.ConfigDefaultL1Test(), Exec: &gethexec.Config{RecordingDatabase: gethexec.DefaultBlockRecorderConfig}}
			if err := configureValidation(cfg, "ws://unused", c.chainTip, true); err != nil {
				t.Fatalf("configureValidation: %v", err)
			}
			c.hook(cfg.Exec)
			if err := checkValidation(cfg, c.chainTip, true); err == nil {
				t.Fatal("want error, got nil")
			}
		})
	}
}

func TestConfigureValidationSetsUpNode(t *testing.T) {
	cases := []struct {
		name        string
		scheme      StateScheme
		chainTip    bool
		wantMode    string
		wantScheme  StateScheme
		wantArchive bool
	}{
		{
			name:        "legacy forces hash",
			wantMode:    gethexec.BlockRecorderModeLegacy,
			wantScheme:  StateSchemeHash,
			wantArchive: true,
		},
		{
			name:       "chain-tip on hash",
			scheme:     StateSchemeHash,
			chainTip:   true,
			wantMode:   gethexec.BlockRecorderModeChainTip,
			wantScheme: StateSchemeHash,
		},
		{
			name:       "chain-tip on path",
			scheme:     StateSchemePath,
			chainTip:   true,
			wantMode:   gethexec.BlockRecorderModeChainTip,
			wantScheme: StateSchemePath,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			execCfg := &gethexec.Config{RecordingDatabase: gethexec.DefaultBlockRecorderConfig}
			execCfg.Caching.StateScheme = string(c.scheme)
			nodeCfg := arbnode.ConfigDefaultL1Test()
			cfg := &NodeConfig{Node: nodeCfg, Exec: execCfg}
			if err := configureValidation(cfg, "ws://valnode", c.chainTip, true); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if err := checkValidation(cfg, c.chainTip, true); err != nil {
				t.Fatalf("checkValidation on the untouched config: %v", err)
			}
			if got := execCfg.RecordingDatabase.Mode; got != c.wantMode {
				t.Errorf("RecordingDatabase.Mode = %q, want %q", got, c.wantMode)
			}
			if got := execCfg.Caching.StateScheme; got != string(c.wantScheme) {
				t.Errorf("StateScheme = %q, want %q", got, c.wantScheme)
			}
			if execCfg.Caching.Archive != c.wantArchive {
				t.Errorf("Caching.Archive = %v, want %v", execCfg.Caching.Archive, c.wantArchive)
			}
			if !nodeCfg.BlockValidator.Enable {
				t.Error("BlockValidator.Enable not set")
			}
			if url := nodeCfg.BlockValidator.ValidationServerConfigs[0].URL; url != "ws://valnode" {
				t.Errorf("ValidationServerConfigs[0].URL = %q, want ws://valnode", url)
			}
		})
	}
}

func TestValidationOptionPanics(t *testing.T) {
	mustPanic(t, "Validates given twice to one node", func() {
		b := newBuilder()
		WithValidation()(b)
		WithValidation()(b)
	})
	mustPanic(t, "WithChainTipBlockRecorder applied twice", func() {
		b := newBuilder()
		WithChainTipBlockRecorder()(b)
		WithChainTipBlockRecorder()(b)
	})
	mustPanic(t, "WithChainTipBlockRecorder requires a validating node", func() {
		b := newBuilder()
		WithL1()(b)
		WithChainTipBlockRecorder()(b)
		b.validate()
	})
}

func TestValidatorStampsSpec(t *testing.T) {
	for name, opts := range map[string][]TestOption{
		"sequencer": {WithL1(), WithValidation()},
		"follower":  {WithMultiNode(FollowerValidates())},
		"staker":    {WithStakingValidation()},
	} {
		b := newBuilder()
		WithValidatorKind(ValidatorArbitrator)(b)
		for _, o := range opts {
			o(b)
		}
		b.validate()
		if got := b.freeze("").validator; got.IsNone() || got.Unwrap() != ValidatorArbitrator {
			t.Errorf("%s: validator = %v, want arbitrator", name, got)
		}
	}
	jit := newBuilder()
	WithL1()(jit)
	WithValidation()(jit)
	if got := jit.freeze("").validator; got.IsNone() || got.Unwrap() != ValidatorJIT {
		t.Errorf("default validator = %v, want jit", got)
	}
	WithValidatorKind(ValidatorJIT)(jit)
	if got := jit.freeze("").validator; got.IsNone() || got.Unwrap() != ValidatorJIT {
		t.Errorf("pinned validator = %v, want jit", got)
	}
	if got := newBuilder().freeze("").validator; got.IsSome() {
		t.Errorf("non-validating validator = %v, want none", got.Unwrap())
	}
}

func TestValidatorOptionPanics(t *testing.T) {
	mustPanic(t, "WithValidatorKind invalid kind", func() {
		WithValidatorKind("bogus")(newBuilder())
	})
	mustPanic(t, "WithValidatorKind applied twice", func() {
		b := newBuilder()
		WithValidatorKind(ValidatorJIT)(b)
		WithValidatorKind(ValidatorArbitrator)(b)
	})
	mustPanic(t, "WithValidatorKind requires a validating node", func() {
		b := newBuilder()
		WithMultiNode()(b)
		WithValidatorKind(ValidatorArbitrator)(b)
		b.validate()
	})
	mustPanic(t, "MatrixValidatorKind requires a validating node", func() {
		b := newBuilder()
		WithL1()(b)
		MatrixValidatorKind(ValidatorJIT, ValidatorArbitrator)(b)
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

func TestBlockRecorderPerCell(t *testing.T) {
	tests := []struct {
		name         string
		opts         []TestOption
		sp           scheduleParams
		wantChainTip bool
	}{
		{"validation on pinned path", []TestOption{WithL1(), WithStateScheme(StateSchemePath), WithValidation()}, scheduleParams{}, true},
		{"validation on env-default path", []TestOption{WithL1(), WithValidation()}, scheduleParams{DefaultStateScheme: containers.Some(StateSchemePath)}, true},
		{"staking-validation on forced path", []TestOption{WithStakingValidation()}, scheduleParams{StateScheme: containers.Some(StateSchemePath)}, true},
		{"follower validation on env-default path", []TestOption{WithMultiNode(FollowerValidates())}, scheduleParams{DefaultStateScheme: containers.Some(StateSchemePath)}, true},
		{"validation on hash", []TestOption{WithL1(), WithValidation()}, scheduleParams{StateScheme: containers.Some(StateSchemeHash)}, false},
		{"validation on unresolved scheme", []TestOption{WithL1(), WithValidation()}, scheduleParams{}, false},
		{"chain-tip option on hash", []TestOption{WithL1(), WithValidation(), WithChainTipBlockRecorder()}, scheduleParams{StateScheme: containers.Some(StateSchemeHash)}, true},
		{"no validation on path", []TestOption{WithL1(), WithStateScheme(StateSchemePath)}, scheduleParams{}, false},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			for _, o := range c.opts {
				o(b)
			}
			b.validate()
			cell := expandMatrix(b, c.sp)[0]
			if cell.SkipReason != "" {
				t.Fatalf("skipped: %q", cell.SkipReason)
			}
			if cell.Spec.ChainTipRecorder != c.wantChainTip {
				t.Fatalf("ChainTipRecorder = %v, want %v", cell.Spec.ChainTipRecorder, c.wantChainTip)
			}
		})
	}
}

func TestMatrixPathCellValidatesOnChainTip(t *testing.T) {
	b := newBuilder()
	b.name = "M"
	WithL1()(b)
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
		if cell.SkipReason != "" || !cell.Spec.Validate {
			t.Fatalf("%s: SkipReason = %q, Validate = %v", cell.Spec.Name, cell.SkipReason, cell.Spec.Validate)
		}
		onPath := cell.Spec.StateScheme.Unwrap() == StateSchemePath
		if cell.Spec.ChainTipRecorder != onPath {
			t.Fatalf("%s: ChainTipRecorder = %v, want %v", cell.Spec.Name, cell.Spec.ChainTipRecorder, onPath)
		}
	}
}

func TestStakingValidationTopology(t *testing.T) {
	b := newBuilder()
	WithStakingValidation()(b)
	if b.topology() != TopologyStakingValidation {
		t.Fatalf("topology = %v, want TopologyStakingValidation", b.topology())
	}
	if w := b.weight(); w != weightMax {
		t.Fatalf("weight = %d, want weightMax (%d)", w, weightMax)
	}
	if hooks := expandedHooks(t, b); len(hooks) != 2 {
		t.Fatalf("postHooks = %d, want 2 (validateToHead, verifyStaked)", len(hooks))
	}

	// WithValidation must not downgrade a higher topology.
	WithValidation()(b)
	if b.topology() != TopologyStakingValidation {
		t.Fatalf("WithValidation downgraded topology to %v", b.topology())
	}
	if hooks := expandedHooks(t, b); len(hooks) != 2 {
		t.Fatalf("postHooks with WithValidation = %d, want 2 (validateToHead, verifyStaked)", len(hooks))
	}
}

func TestStakingValidationTopologyConflicts(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want string
	}{
		{"WithStakingValidation twice", []TestOption{WithStakingValidation(), WithStakingValidation()}, "WithStakingValidation applied twice"},
		{"WithMultiNode then WithStakingValidation", []TestOption{WithMultiNode(), WithStakingValidation()}, "conflicts with WithFollower"},
		{"WithStakingValidation then WithMultiNode", []TestOption{WithStakingValidation(), WithMultiNode()}, "conflicts with WithFollower"},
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

func TestValidationHooksRejectAStoppedNode(t *testing.T) {
	stopped := &L2Handle{ChainHandle: ChainHandle{name: "follower"}}
	e := &Env{Spec: Spec{Topology: TopologyStakingValidation}, L2: &L2Handle{stop: func() {}}, L2Followers: []*L2Handle{stopped}}
	for name, hook := range map[string]Hook{"validateToHead": validateToHead, "verifyStaked": verifyStaked} {
		if err := hook(e); err == nil || !strings.Contains(err.Error(), "left follower stopped") {
			t.Errorf("%s = %v, want the stopped-node error", name, err)
		}
	}
}
