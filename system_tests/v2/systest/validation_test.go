// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/pubsub"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/redisutil"
	testflag "github.com/offchainlabs/nitro/util/testhelpers/flag"
	"github.com/offchainlabs/nitro/validator/server_api"
	valnoderedis "github.com/offchainlabs/nitro/validator/valnode/redis"
)

func TestValidatingSequencerStampsBuilder(t *testing.T) {
	b := newBuilder()
	WithL1()(b)
	WithSequencer(Validates())(b)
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
		t.Errorf("checks = %d, want 1 (validateToHead)", len(hooks))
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
	hooks := expandMatrix(b, scheduleParams{})[0].Checks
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

func TestRecordBlockInputsNeedsAValnodeWithoutTheFlag(t *testing.T) {
	defer func(enabled bool) { *testflag.RecordBlockInputsEnable = enabled }(*testflag.RecordBlockInputsEnable)
	*testflag.RecordBlockInputsEnable = false
	failures := recordFailures(func(e *Env) {
		(&L2Handle{ChainHandle: ChainHandle{e: e, name: "follower"}, Consensus: &arbnode.Node{}}).RecordBlockInputs(1)
	})
	if len(failures) != 1 || !strings.Contains(failures[0], "follower has no stateless validator") {
		t.Fatalf("failures = %q, want one naming the missing valnode", failures)
	}
}

func TestFollowerValidatesAddsOneHook(t *testing.T) {
	for name, opts := range map[string][]TestOption{
		"follower only":              {WithFollower(Validates())},
		"two validating followers":   {WithFollower(Validates()), WithFollower(Validates())},
		"validating sequencer first": {WithSequencer(Validates()), WithFollower(Validates())},
		"validating sequencer last":  {WithFollower(Validates()), WithSequencer(Validates())},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBuilder()
			for _, o := range opts {
				o(b)
			}
			b.validate()
			if hooks := expandedHooks(t, b); len(hooks) != 1 {
				t.Fatalf("checks = %d, want 1 (validateToHead)", len(hooks))
			}
			if b.weight() != weightMax {
				t.Fatalf("weight = %d, want weightMax (%d)", b.weight(), weightMax)
			}
		})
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
}

func TestConfigureValidationRejectsEmptyValnodeURL(t *testing.T) {
	if err := configureValidation(newNodeConfig(t, Spec{}, arbnode.ConfigDefaultL1Test(), nil), "", false, true); err == nil {
		t.Fatal("want error, got nil")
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
		WithSequencer(Validates())(b)
		WithSequencer(Validates())(b)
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
		"sequencer": {WithL1(), WithSequencer(Validates())},
		"follower":  {WithFollower(Validates())},
		"staker":    {WithFollower(Stakes())},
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
	WithSequencer(Validates())(jit)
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
		WithL1()(b)
		WithFollower()(b)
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
		"validation first": {WithSequencer(Validates()), WithL1(), WithFollower()},
		"topology first":   {WithL1(), WithFollower(), WithSequencer(Validates())},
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
		{"validation on pinned path", []TestOption{WithL1(), WithStateScheme(StateSchemePath), WithSequencer(Validates())}, scheduleParams{}, true},
		{"validation on env-default path", []TestOption{WithL1(), WithSequencer(Validates())}, scheduleParams{DefaultStateScheme: containers.Some(StateSchemePath)}, true},
		{"staking-validation on forced path", []TestOption{WithFollower(Stakes())}, scheduleParams{StateScheme: containers.Some(StateSchemePath)}, true},
		{"follower validation on env-default path", []TestOption{WithFollower(Validates())}, scheduleParams{DefaultStateScheme: containers.Some(StateSchemePath)}, true},
		{"validation on hash", []TestOption{WithL1(), WithSequencer(Validates())}, scheduleParams{StateScheme: containers.Some(StateSchemeHash)}, false},
		{"validation on unresolved scheme", []TestOption{WithL1(), WithSequencer(Validates())}, scheduleParams{}, false},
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
	WithSequencer(Validates())(b)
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

func TestStakingNodeChecks(t *testing.T) {
	for name, opts := range map[string][]TestOption{
		"follower":  {WithFollower(Stakes())},
		"sequencer": {WithSequencer(Stakes())},
		"wrapper":   {WithStakingValidation()},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBuilder()
			for _, o := range opts {
				o(b)
			}
			b.validate()
			if !b.hasParentChain() {
				t.Fatal("Stakes didn't add the parent chain")
			}
			if w := b.weight(); w != weightMax {
				t.Fatalf("weight = %d, want weightMax (%d)", w, weightMax)
			}
			hooks := expandedHooks(t, b)
			if len(hooks) != 2 || reflect.ValueOf(hooks[1]).Pointer() != reflect.ValueOf(verifyStaked).Pointer() {
				t.Fatalf("checks = %d, want validateToHead then verifyStaked", len(hooks))
			}
		})
	}
}

func TestStakingBesideDeclaredFollowers(t *testing.T) {
	for name, opts := range map[string][]TestOption{
		"a follower then a staker": {WithL1(), WithFollower(), WithFollower(Stakes())},
		"a staker then a follower": {WithFollower(Stakes()), WithL1(), WithFollower()},
		"two stakers":              {WithFollower(Stakes()), WithFollower(Stakes())},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBuilder()
			for _, o := range opts {
				o(b)
			}
			b.validate()
			if len(b.followers) != 2 {
				t.Fatalf("followers = %d, want 2", len(b.followers))
			}
		})
	}
}

func TestHarnessChecksRunBeforeTheTestsOwn(t *testing.T) {
	own := func(*Env) {}
	b := newBuilder()
	WithCheck(own)(b)
	WithFollower(Stakes())(b)
	var got []uintptr
	for _, h := range expandMatrix(b, scheduleParams{})[0].Checks {
		got = append(got, reflect.ValueOf(h).Pointer())
	}
	want := []uintptr{reflect.ValueOf(validateToHead).Pointer(), reflect.ValueOf(verifyStaked).Pointer()}
	if len(got) != 3 || !slices.Equal(got[:2], want) {
		t.Fatalf("checks = %v, want validateToHead, verifyStaked %v, then the test's own", got, want)
	}

	b = newBuilder()
	WithL1()(b)
	WithCheck(own)(b)
	applyFollowerExec(b, scheduleParams{FollowerExec: "arb-reth"})
	checks := expandMatrix(b, scheduleParams{})[0].Checks
	if len(checks) != 2 || reflect.ValueOf(checks[0]).Pointer() != reflect.ValueOf((*Env).waitFollowersSynced).Pointer() {
		t.Fatalf("checks = %d, want waitFollowersSynced, then the test's own", len(checks))
	}
}

func TestStakesConflicts(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want string
	}{
		{"Stakes twice", []TestOption{WithFollower(Stakes(), Stakes())}, "Stakes given twice"},
		{"Validates then Stakes", []TestOption{WithFollower(Validates(), Stakes())}, "Stakes implies Validates"},
		{"Stakes then Validates", []TestOption{WithSequencer(Stakes()), WithSequencer(Validates())}, "Stakes implies Validates"},
		{"Stakes with ExecutionClientOnly", []TestOption{WithFollower(Stakes(), ExecutionClientOnly())}, "Stakes conflicts with ExecutionClientOnly"},
		{"fast confirmation without a staker", []TestOption{WithL1(), WithFastConfirmation()}, "requires a staking node"},
		{"two fast confirmers", []TestOption{WithFollower(Stakes()), WithFastConfirmation(), WithFastConfirmation(SafeConfirms(1))}, "fast confirmation given twice"},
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

func TestFastConfirmerArgumentsPanic(t *testing.T) {
	mustPanic(t, "takes one FastConfirmer", func() { WithFastConfirmation(ValidatorConfirms(), SafeConfirms(0)) })
	mustPanic(t, "zero or more extra owners", func() { SafeConfirms(-1) })
}

func TestValidationHooksRejectAStoppedNode(t *testing.T) {
	stopped := &L2Handle{ChainHandle: ChainHandle{name: "follower"}}
	e := &Env{Spec: Spec{Topology: TopologyMultiNode}, L2: &L2Handle{stop: func() {}}, L2Followers: []*L2Handle{stopped}}
	for name, hook := range map[string]Hook{"validateToHead": validateToHead, "verifyStaked": verifyStaked} {
		if err := hook(e); err == nil || !strings.Contains(err.Error(), "left follower stopped") {
			t.Errorf("%s = %v, want the stopped-node error", name, err)
		}
	}
}

func TestCreateValidationStreams(t *testing.T) {
	srv := miniredis.RunT(t)
	root := common.HexToHash("0x01")
	cfg := valnoderedis.TestValidationServerConfig
	cfg.RedisURL = "redis://" + srv.Addr()
	cfg.ModuleRoots = []string{root.Hex()}
	if err := createValidationStreams(t.Context(), &cfg); err != nil {
		t.Fatal(err)
	}
	client, err := redisutil.RedisClientFromURL(cfg.RedisURL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, stream := range []string{server_api.RedisStreamForRoot(cfg.StreamPrefix, root), server_api.RedisBoldStreamForRoot(cfg.StreamPrefix, root)} {
		if !pubsub.StreamExists(t.Context(), stream, client) {
			t.Errorf("stream %s missing", stream)
		}
	}
}
