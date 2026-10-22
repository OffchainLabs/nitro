// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/rollupgen"
	"github.com/offchainlabs/nitro/statetransfer"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/util/containers"
)

// TestOption mutates a fresh internal builder during Test. Functions
// (not values) so they compose via Compose() and form preset vars.
type TestOption func(*builder)

// Named overrides the reflection-derived test name. Use when the same scenario
// is registered with multiple configurations, or for a closure, whose name
// can't be derived. Panics if called twice or if name is empty or contains "/".
func Named(name string) TestOption {
	return func(b *builder) {
		if name == "" || strings.Contains(name, "/") {
			panic(fmt.Sprintf("systest: Named(%q): name must be non-empty and must not contain '/'", name))
		}
		if b.name != "" {
			panic(fmt.Sprintf("systest: Named applied twice (existing=%q, new=%q)", b.name, name))
		}
		b.name = name
	}
}

// WithArbOS declares the ArbOS version this test runs on. The test skips when
// -systest.arbos names another version. Panics if applied twice or if combined
// with MatrixArbOS.
func WithArbOS(v uint64) TestOption {
	return func(b *builder) {
		if v == 0 {
			panic("systest: WithArbOS version must be positive")
		}
		if b.arbOS.IsSome() {
			panic(fmt.Sprintf("systest: WithArbOS applied twice (existing=%d, new=%d)", b.arbOS.Unwrap(), v))
		}
		if _, ok := b.dims[axisArbOS]; ok {
			panic(fmt.Sprintf("systest: WithArbOS(%d) conflicts with MatrixArbOS on same axis", v))
		}
		b.arbOS = containers.Some(v)
	}
}

// WithStateScheme declares the state scheme this test runs on. Panics if
// applied twice or if combined with MatrixStateScheme.
func WithStateScheme(s StateScheme) TestOption {
	return func(b *builder) {
		if !s.Valid() {
			panic(fmt.Sprintf("systest: WithStateScheme invalid scheme %q", s))
		}
		if b.stateScheme.IsSome() {
			panic(fmt.Sprintf("systest: WithStateScheme applied twice (existing=%q, new=%q)", b.stateScheme.Unwrap(), s))
		}
		if _, ok := b.dims[axisStateScheme]; ok {
			panic(fmt.Sprintf("systest: WithStateScheme(%q) conflicts with MatrixStateScheme on same axis", s))
		}
		b.stateScheme = containers.Some(s)
	}
}

// WithDBEngine declares the db engine this test runs on. Panics if applied
// twice or if combined with MatrixDBEngine.
func WithDBEngine(e DBEngine) TestOption {
	return func(b *builder) {
		if !e.Valid() {
			panic(fmt.Sprintf("systest: WithDBEngine invalid engine %q", e))
		}
		if b.dbEngine.IsSome() {
			panic(fmt.Sprintf("systest: WithDBEngine applied twice (existing=%q, new=%q)", b.dbEngine.Unwrap(), e))
		}
		if _, ok := b.dims[axisDBEngine]; ok {
			panic(fmt.Sprintf("systest: WithDBEngine(%q) conflicts with MatrixDBEngine on same axis", e))
		}
		b.dbEngine = containers.Some(e)
	}
}

// MatrixArbOS declares a matrix axis over ArbOS versions, so the test runs once
// per value. Panics if no values are given, if combined with WithArbOS, or if
// applied twice.
func MatrixArbOS(vs ...uint64) TestOption {
	if len(vs) == 0 {
		panic("systest: MatrixArbOS requires at least one value")
	}
	seen := map[uint64]bool{}
	for _, v := range vs {
		if v == 0 {
			panic("systest: MatrixArbOS versions must be positive")
		}
		if seen[v] {
			panic(fmt.Sprintf("systest: MatrixArbOS has duplicate value %d", v))
		}
		seen[v] = true
	}
	variants := mkArbOSAxis(vs)
	return func(b *builder) {
		if b.arbOS.IsSome() {
			panic(fmt.Sprintf("systest: MatrixArbOS(...) conflicts with WithArbOS(%d) pin on same axis", b.arbOS.Unwrap()))
		}
		if _, ok := b.dims[axisArbOS]; ok {
			panic("systest: MatrixArbOS(...) applied twice")
		}
		b.dims[axisArbOS] = variants
	}
}

// MatrixStateScheme declares a matrix axis over state schemes.
// Panics if no values are given, if combined with WithStateScheme, or if
// applied twice.
func MatrixStateScheme(ss ...StateScheme) TestOption {
	if len(ss) == 0 {
		panic("systest: MatrixStateScheme requires at least one value")
	}
	seen := map[StateScheme]bool{}
	for _, s := range ss {
		if !s.Valid() {
			panic(fmt.Sprintf("systest: MatrixStateScheme invalid scheme %q", s))
		}
		if seen[s] {
			panic(fmt.Sprintf("systest: MatrixStateScheme has duplicate value %q", s))
		}
		seen[s] = true
	}
	variants := mkStateSchemeAxis(ss)
	return func(b *builder) {
		if b.stateScheme.IsSome() {
			panic(fmt.Sprintf("systest: MatrixStateScheme(...) conflicts with WithStateScheme(%q) pin on same axis", b.stateScheme.Unwrap()))
		}
		if _, ok := b.dims[axisStateScheme]; ok {
			panic("systest: MatrixStateScheme(...) applied twice")
		}
		b.dims[axisStateScheme] = variants
	}
}

// MatrixDBEngine declares a matrix axis over db engines. Panics if no values
// are given, if combined with WithDBEngine, or if applied twice.
func MatrixDBEngine(es ...DBEngine) TestOption {
	if len(es) == 0 {
		panic("systest: MatrixDBEngine requires at least one value")
	}
	seen := map[DBEngine]bool{}
	for _, e := range es {
		if !e.Valid() {
			panic(fmt.Sprintf("systest: MatrixDBEngine invalid engine %q", e))
		}
		if seen[e] {
			panic(fmt.Sprintf("systest: MatrixDBEngine has duplicate value %q", e))
		}
		seen[e] = true
	}
	variants := mkDBEngineAxis(es)
	return func(b *builder) {
		if b.dbEngine.IsSome() {
			panic(fmt.Sprintf("systest: MatrixDBEngine(...) conflicts with WithDBEngine(%q) pin on same axis", b.dbEngine.Unwrap()))
		}
		if _, ok := b.dims[axisDBEngine]; ok {
			panic("systest: MatrixDBEngine(...) applied twice")
		}
		b.dims[axisDBEngine] = variants
	}
}

// MatrixValidatorKind declares a matrix axis over validator kinds. Panics unless the test
// validates, if no values are given, if combined with WithValidatorKind, or if
// applied twice.
func MatrixValidatorKind(ks ...ValidatorKind) TestOption {
	if len(ks) == 0 {
		panic("systest: MatrixValidatorKind requires at least one value")
	}
	seen := map[ValidatorKind]bool{}
	for _, k := range ks {
		if !k.Valid() {
			panic(fmt.Sprintf("systest: MatrixValidatorKind invalid kind %q", k))
		}
		if seen[k] {
			panic(fmt.Sprintf("systest: MatrixValidatorKind has duplicate value %q", k))
		}
		seen[k] = true
	}
	variants := mkValidatorAxis(ks)
	return func(b *builder) {
		if b.validator.IsSome() {
			panic(fmt.Sprintf("systest: MatrixValidatorKind(...) conflicts with WithValidatorKind(%q) pin on same axis", b.validator.Unwrap()))
		}
		if _, ok := b.dims[axisValidator]; ok {
			panic("systest: MatrixValidatorKind(...) applied twice")
		}
		b.dims[axisValidator] = variants
	}
}

// MatrixValidator is MatrixValidatorKind under its older name.
func MatrixValidator(ks ...ValidatorKind) TestOption { return MatrixValidatorKind(ks...) }

// WithCategory tags this test with a named category; untagged tests are in the
// default one. Tests run only when their category is enabled.
// Panics if applied twice.
func WithCategory(c string) TestOption {
	return func(b *builder) {
		if c == "" || c == defaultCategory {
			panic(fmt.Sprintf("systest: WithCategory(%q): the default category is implicit", c))
		}
		if b.category != defaultCategory {
			panic(fmt.Sprintf("systest: WithCategory applied twice (existing=%q, new=%q)", b.category, c))
		}
		b.category = c
	}
}

// MinArbOS sets the minimum ArbOS version this test supports. The default
// version counts, so a minimum above it skips the test unless the test or a flag
// sets a version that meets it. Panics if zero, if applied twice, or if above
// MaxArbOS.
func MinArbOS(v uint64) TestOption {
	return func(b *builder) {
		if v == 0 {
			panic("systest: MinArbOS version must be positive")
		}
		if b.minArbOS != 0 {
			panic(fmt.Sprintf("systest: MinArbOS applied twice (existing=%d, new=%d)", b.minArbOS, v))
		}
		b.minArbOS = v
	}
}

// MaxArbOS sets the maximum ArbOS version this test supports. The default
// version counts, so a maximum below it skips the test unless the test or a flag
// sets a version that meets it. Panics if zero, if applied twice, or if below
// MinArbOS.
func MaxArbOS(v uint64) TestOption {
	return func(b *builder) {
		if v == 0 {
			panic("systest: MaxArbOS version must be positive")
		}
		if b.maxArbOS != 0 {
			panic(fmt.Sprintf("systest: MaxArbOS applied twice (existing=%d, new=%d)", b.maxArbOS, v))
		}
		b.maxArbOS = v
	}
}

// WithTimeout overrides the per-scenario wall-clock backstop
// (-systest.test-timeout) for this test. Panics if non-positive or applied twice.
// A run fails without building if d plus the teardown margin reaches go test's -timeout.
func WithTimeout(d time.Duration) TestOption {
	return func(b *builder) {
		if d <= 0 {
			panic(fmt.Sprintf("systest: WithTimeout(%v) must be positive", d))
		}
		if b.timeout != 0 {
			panic(fmt.Sprintf("systest: WithTimeout applied twice (existing=%v, new=%v)", b.timeout, d))
		}
		b.timeout = d
	}
}

// SkipOnStateSchemes skips the test when its resolved state scheme matches any
// listed scheme. Panics on an invalid scheme.
func SkipOnStateSchemes(ss ...StateScheme) TestOption {
	return func(b *builder) {
		for _, s := range ss {
			if !s.Valid() {
				panic(fmt.Sprintf("systest: SkipOnStateSchemes invalid scheme %q", s))
			}
			b.skipStateSchemes = append(b.skipStateSchemes, s)
		}
	}
}

// SkipOnRace skips the test when the binary is built with the race detector,
// for tests too timing-sensitive or slow to pass reliably under -race.
func SkipOnRace() TestOption {
	return func(b *builder) { b.skipOnRace = true }
}

// WithArbOSInit seeds ArbOS init params into the L2 genesis. Panics if applied
// twice.
func WithArbOSInit(init params.ArbOSInit) TestOption {
	return func(b *builder) {
		if b.arbOSInit != nil {
			panic("systest: WithArbOSInit applied twice")
		}
		b.arbOSInit = &init
	}
}

// WithoutChainOwner skips the default setup step that makes the Owner account a
// chain owner. For tests that need a pristine chain. Panics if applied twice.
func WithoutChainOwner() TestOption {
	return func(b *builder) {
		if b.skipChainOwner {
			panic("systest: WithoutChainOwner applied twice")
		}
		b.skipChainOwner = true
	}
}

// WithExclusive runs the test alone, for a test that measures wall-clock timing
// or changes process-wide state other tests read. Panics if applied twice.
func WithExclusive() TestOption {
	return func(b *builder) {
		if b.exclusive {
			panic("systest: WithExclusive applied twice")
		}
		b.exclusive = true
	}
}

// WithLogCapture records log output at level or above from before the node build
// until after teardown, for Env.WaitForLog and Env.RequireNotLogged, which any
// goroutine may call. The level sets what's captured, not what's printed. The
// test runs alone, as with WithExclusive, because a record carries no scenario
// identity. Panics if applied twice.
func WithLogCapture(level slog.Level) TestOption {
	return func(b *builder) {
		if b.logCapture.IsSome() {
			panic("systest: WithLogCapture applied twice")
		}
		b.logCapture = containers.Some(level)
	}
}

// WithRPCEndpoints exposes HTTP+WS on the L2 stack so tests can dial
// L2Handle.HTTPClient / WSClient. Off by default — tests use the in-process Client.
func WithRPCEndpoints() TestOption {
	return func(b *builder) { b.exposeRPC = true }
}

// WithAddressFilter enables transaction filtering on the sequencer, starting
// from an empty list that L2Handle.SetFilteredAddresses replaces.
func WithAddressFilter() TestOption {
	return func(b *builder) { b.addressFilter = true }
}

// WithPostHook appends a hook run after the scenario completes without a fatal
// assertion. Hook errors fail the test via t.Errorf so all hooks attempt before exit.
// A validating test runs validateToHead before every WithPostHook hook.
func WithPostHook(h Hook) TestOption {
	return func(b *builder) { b.postHooks = append(b.postHooks, h) }
}

// WithPreBuild runs p's start before each run builds its nodes. Every matrix
// cell and Named registration gets its own resource. The scenario and a
// follower's Follower*Config mutators read the result with p.Get.
//
// Cleanups registered on PreBuildEnv.T run after the nodes stop. A start that
// fails through T, panics, or returns after the time limit fails the run before
// the build, and the cleanups registered so far still run. Panics if p is nil or
// applied twice.
func WithPreBuild[T any](p *PreBuild[T]) TestOption {
	if p == nil {
		panic("systest: WithPreBuild requires a non-nil PreBuild")
	}
	return func(b *builder) {
		if slices.Contains(b.preBuilds, preBuilder(p)) {
			panic("systest: WithPreBuild applied twice for one PreBuild")
		}
		b.preBuilds = append(b.preBuilds, p)
	}
}

// WithPrestateTracerChecks checks the L2's prestateTracer diffs against its
// state at every block once the scenario completes.
func WithPrestateTracerChecks() TestOption {
	return WithPostHook(func(e *Env) error {
		return arbtest.CheckPrestateTracer(e.Ctx, e.L2.ExecNode.Backend.BlockChain(), e.L2.Client.Client())
	})
}

// WithInitDataOverride registers a function that mutates the L2 genesis init data
// (accounts, contracts, balances) before the chain is built. Multiple accumulate;
// each runs once per L2 node per matrix cell, concurrently across cells — keep it stateless.
func WithInitDataOverride(f func(*statetransfer.ArbosInitializationInfo)) TestOption {
	return func(b *builder) {
		b.initDataOverrides = append(b.initDataOverrides, func(info *arbtest.BlockchainTestInfo) { f(&info.ArbInitData) })
	}
}

// WithGenesisAccount funds name with balance in the L2 genesis and keys it in
// env.L2.Info. Panics at init on an empty name, on Owner or Faucet, which are
// already funded, and on a nil or negative balance.
func WithGenesisAccount(name string, balance *big.Int) TestOption {
	return func(b *builder) {
		if name == "" || name == "Owner" || name == "Faucet" {
			panic(fmt.Sprintf("systest: WithGenesisAccount(%q): name must be non-empty and not Owner or Faucet", name))
		}
		if balance == nil || balance.Sign() < 0 {
			panic(fmt.Sprintf("systest: WithGenesisAccount(%q): balance must be non-negative", name))
		}
		balance := new(big.Int).Set(balance)
		b.initDataOverrides = append(b.initDataOverrides, func(info *arbtest.BlockchainTestInfo) {
			info.GenerateGenesisAccount(name, balance)
		})
	}
}

// WithExecConfigOverride registers a function that mutates the execution config
// of every L2 node built, after defaults are applied and before the config is
// frozen. Escape hatch for v1-style raw poking. Multiple accumulate; each runs
// once per L2 node per matrix cell, concurrently across cells — keep it stateless.
func WithExecConfigOverride(f func(*gethexec.Config)) TestOption {
	return func(b *builder) { b.execOverrides = append(b.execOverrides, f) }
}

// WithoutExternalFollower opts the scenario out of -systest.follower-exec, as a
// scenario that stops or restarts a node needs.
func WithoutExternalFollower() TestOption {
	return func(b *builder) { b.skipExternalFollower = true }
}

// WithRestartableNode pins an on-disk engine and opts out of the external follower,
// as Restart needs. Combining the option with WithDBEngine or MatrixDBEngine panics at init.
func WithRestartableNode() TestOption {
	return Compose(WithDBEngine(DBEnginePebble), WithoutExternalFollower())
}

// WithNodeConfigOverride mutates the consensus (arbnode) config of every L2
// node built. Same contract as WithExecConfigOverride.
func WithNodeConfigOverride(f func(*arbnode.Config)) TestOption {
	return func(b *builder) { b.nodeOverrides = append(b.nodeOverrides, f) }
}

// WithStackConfigOverride mutates the geth stack config (HTTP, WS, P2P,
// DB engine, …) of every L2 node built. Same contract as WithExecConfigOverride.
func WithStackConfigOverride(f func(*node.Config)) TestOption {
	return func(b *builder) { b.stackOverrides = append(b.stackOverrides, f) }
}

// WithChainConfigOverride mutates the L2 chain config (ArbOS chain params,
// code-size limits, …) before the chain is built. Same contract as WithExecConfigOverride.
func WithChainConfigOverride(f func(*params.ChainConfig)) TestOption {
	return func(b *builder) { b.chainConfigOverrides = append(b.chainConfigOverrides, f) }
}

// WithRollupConfigOverride mutates the BOLD rollup's deploy config after the harness
// sets its defaults and the fast-confirmation fields. f runs once per run, concurrently
// across cells — keep it stateless. Panics at init without a parent chain.
func WithRollupConfigOverride(f func(*rollupgen.Config)) TestOption {
	return func(b *builder) { b.rollupConfigOverrides = append(b.rollupConfigOverrides, f) }
}

// WithL1 builds the test on a real parent chain (L1 + sequencer L2 with batch
// posting and inbox reading) instead of the default L2-only node. Panics
// if combined with another topology option.
func WithL1() TestOption {
	return func(b *builder) {
		setTopology(b, TopologyL1L2, "WithL1")
	}
}

// WithL1GenesisOverrides merges overrides into the external L1's genesis chain
// config, on top of the preset's forkScheduleOverrides in l1-forks.json. The
// test wins per key, and a nil value deletes the key. Later calls win per key
// too. Panics on an L2-only test.
func WithL1GenesisOverrides(overrides map[string]any) TestOption {
	return func(b *builder) {
		if b.l1GenesisOverrides == nil {
			b.l1GenesisOverrides = map[string]any{}
		}
		maps.Copy(b.l1GenesisOverrides, overrides)
	}
}

// WithL1HTTP serves the external L1 at L1Handle.HTTPEndpoint for a process the
// test starts. A transaction sent there isn't mined, and the endpoint has no
// safe or finalized block. Panics on an L2-only test.
func WithL1HTTP() TestOption {
	return func(b *builder) { b.l1HTTP = true }
}

// WithModuleRoot deploys the rollup on the machine in target/machines/<machine>, which every
// validating node then validates on. The machine has to be built before the test binary starts.
// Panics if empty, if applied twice, or on an L2-only test.
func WithModuleRoot(machine string) TestOption {
	return func(b *builder) {
		if machine == "" {
			panic("systest: WithModuleRoot machine must be non-empty")
		}
		if b.moduleRoot != "" {
			panic(fmt.Sprintf("systest: WithModuleRoot applied twice (existing=%q, new=%q)", b.moduleRoot, machine))
		}
		b.moduleRoot = machine
	}
}

// RequireL1Fork skips the test unless NITRO_TEST_L1_FORK selects fork's preset.
// Panics on an L2-only test. When the L1 fork can't be resolved, the test
// runs and fails when it builds the L1.
func RequireL1Fork(fork forks.Fork) TestOption {
	return func(b *builder) { b.requiredL1Fork = containers.Some(fork) }
}

// WithMultiNode builds an L1 + sequencer L2 plus a follower L2 syncing
// via L1 (env.Followers()), configured by opts. Each call adds another follower,
// in env.L2Followers order. Panics if combined with another topology option.
func WithMultiNode(opts ...FollowerOption) TestOption {
	return func(b *builder) {
		if b.topology != TopologyMultiNode {
			setTopology(b, TopologyMultiNode, "WithMultiNode")
		}
		var f followerSpec
		for _, o := range opts {
			o(&f)
		}
		b.followers = append(b.followers, f)
	}
}

// WithL3 builds an L3 sequencer (env.L3) whose parent chain is the L2, and funds
// whichever of RollupOwner, Sequencer, Validator, and User env.L2.Info lacks. L3
// nodes never validate. Of the L2's settings, they use only the ArbOS version,
// state scheme, DB engine, and WithRPCEndpoints. Requires WithL1, WithMultiNode,
// or WithStakingValidation.
func WithL3() TestOption {
	return func(b *builder) {
		if b.l3 {
			panic("systest: WithL3 applied twice")
		}
		b.l3 = true
	}
}

// WithL3Follower adds an L3 follower (env.L3Followers) that syncs from the L3's
// batches on the L2. Only the Follower*Config options apply. Requires WithL3.
func WithL3Follower(opts ...FollowerOption) TestOption {
	return func(b *builder) {
		var f followerSpec
		for _, o := range opts {
			o(&f)
		}
		b.l3Followers = append(b.l3Followers, f)
	}
}

// FollowerOption configures one WithMultiNode or WithL3Follower follower. Its
// config mutators run after the harness's follower defaults.
type FollowerOption func(*followerSpec)

// followerSpec is one WithMultiNode or WithL3Follower follower.
type followerSpec struct {
	node  []func(*arbnode.Config, *Env)
	exec  []func(*gethexec.Config, *Env)
	stack []func(*node.Config, *Env)

	execClientOnly bool
	validates      bool
	sequences      bool
}

func (f followerSpec) customized() bool {
	return len(f.node)+len(f.exec)+len(f.stack) > 0 || f.execClientOnly || f.validates || f.sequences
}

// FollowerNodeConfig mutates this follower's consensus config. The Env holds the built
// L1, the sequencer, and earlier followers, whose endpoints exist only after build.
func FollowerNodeConfig(f func(*arbnode.Config, *Env)) FollowerOption {
	return func(s *followerSpec) { s.node = append(s.node, f) }
}

// FollowerExecConfig mutates this follower's execution config. Its Env is FollowerNodeConfig's.
func FollowerExecConfig(f func(*gethexec.Config, *Env)) FollowerOption {
	return func(s *followerSpec) { s.exec = append(s.exec, f) }
}

// FollowerStackConfig mutates this follower's geth stack config. Its Env is FollowerNodeConfig's.
func FollowerStackConfig(f func(*node.Config, *Env)) FollowerOption {
	return func(s *followerSpec) { s.stack = append(s.stack, f) }
}

// FollowerExecutionClientOnly connects this follower's consensus to its execution
// node through the plain ExecutionClient interface, with no recorder or sequencer.
func FollowerExecutionClientOnly() FollowerOption {
	return func(s *followerSpec) { s.execClientOnly = true }
}

// FollowerSequences makes this follower a second sequencer, built from
// arbnode.ConfigDefaultL1Test with its batch poster off.
func FollowerSequences() FollowerOption {
	return func(s *followerSpec) { s.sequences = true }
}

// FollowerValidates runs block validation on this follower. WithValidation
// validates on the sequencer only.
func FollowerValidates() FollowerOption {
	return func(s *followerSpec) { s.validates = true }
}

// WithValidation enables block validation for this test, with JIT unless
// WithValidatorKind or MatrixValidatorKind picks another validator. Requires a topology
// with a parent chain, and panics without one. Validation runs after the
// scenario returns.
func WithValidation() TestOption {
	return func(b *builder) {
		if b.validation {
			panic("systest: WithValidation applied twice")
		}
		b.validation = true
	}
}

// WithValidatorKind declares the validator every validating node in this test runs. Panics
// unless the test validates, if applied twice, or if combined with MatrixValidatorKind.
func WithValidatorKind(k ValidatorKind) TestOption {
	return func(b *builder) {
		if !k.Valid() {
			panic(fmt.Sprintf("systest: WithValidatorKind invalid kind %q", k))
		}
		if b.validator.IsSome() {
			panic(fmt.Sprintf("systest: WithValidatorKind applied twice (existing=%q, new=%q)", b.validator.Unwrap(), k))
		}
		if _, ok := b.dims[axisValidator]; ok {
			panic(fmt.Sprintf("systest: WithValidatorKind(%q) conflicts with MatrixValidatorKind on same axis", k))
		}
		b.validator = containers.Some(k)
	}
}

// WithValidator is WithValidatorKind under its older name.
func WithValidator(k ValidatorKind) TestOption { return WithValidatorKind(k) }

// WithChainTipBlockRecorder validates this test's hash cells on the chain-tip block recorder,
// which its path cells always use. Without it, hash cells use the legacy recorder.
func WithChainTipBlockRecorder() TestOption {
	return func(b *builder) {
		if b.chainTipRecorder {
			panic("systest: WithChainTipBlockRecorder applied twice")
		}
		b.chainTipRecorder = true
	}
}

// WithStakingValidation builds an L1 + sequencer L2 plus a follower L2 (env.L2Followers) that
// runs block validation and a staker. Requires wasm machines.
// Panics if combined with another topology option.
func WithStakingValidation() TestOption {
	return func(b *builder) {
		setTopology(b, TopologyStakingValidation, "WithStakingValidation")
		b.followers = append(b.followers, followerSpec{validates: true})
		b.postHooks = append(b.postHooks, verifyStaked)
	}
}

// WithFastConfirmation makes the staking follower's own validator the rollup's
// AnyTrustFastConfirmer and puts the confirmation period out of reach. Only
// fast confirmation can then advance the confirmed assertion. Requires
// WithStakingValidation.
func WithFastConfirmation() TestOption {
	return func(b *builder) {
		setFastConfirm(b, FastConfirmValidator, "WithFastConfirmation")
	}
}

// WithSafeFastConfirmation points the rollup's AnyTrustFastConfirmer at a Safe
// that both staking followers' validators own, so neither confirms alone. This
// option builds the second follower. Requires WithStakingValidation.
func WithSafeFastConfirmation() TestOption {
	return func(b *builder) {
		setFastConfirm(b, FastConfirmSafe, "WithSafeFastConfirmation")
	}
}

// WithSafeFastConfirmationWithoutQuorum deploys the same Safe as
// WithSafeFastConfirmation but starts only the first staker. The threshold then
// stays out of reach for as long as a scenario watches. Requires
// WithStakingValidation.
func WithSafeFastConfirmationWithoutQuorum() TestOption {
	return func(b *builder) {
		setFastConfirm(b, FastConfirmSafeWithoutQuorum, "WithSafeFastConfirmationWithoutQuorum")
	}
}

// setTopology pins the node layout, rejecting a second topology option.
func setTopology(b *builder, topo Topology, name string) {
	if b.topology == topo {
		panic(fmt.Sprintf("systest: %s applied twice", name))
	}
	if b.topology != TopologyL2Only {
		panic(fmt.Sprintf("systest: %s conflicts with another topology option", name))
	}
	b.topology = topo
}

// setFastConfirm picks the fast confirmer, rejecting a second fast-confirmation
// option.
func setFastConfirm(b *builder, mode FastConfirmMode, name string) {
	if b.fastConfirm == mode {
		panic(fmt.Sprintf("systest: %s applied twice", name))
	}
	if b.fastConfirm != FastConfirmOff {
		panic(fmt.Sprintf("systest: %s conflicts with another fast-confirmation option", name))
	}
	b.fastConfirm = mode
}

// Compose collapses multiple TestOptions into one — used to define presets:
//
//	var Challenge = Compose(WithCategory("challenge"), WithL1())
func Compose(opts ...TestOption) TestOption {
	return func(b *builder) {
		for _, o := range opts {
			o(b)
		}
	}
}
