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
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	"github.com/offchainlabs/nitro/statetransfer"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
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
// -systest.arbos names another version. Panics if applied twice, if combined
// with MatrixArbOS, or if v is outside the test's MinArbOS and MaxArbOS range
// or above MaxDebugArbosVersionSupported.
func WithArbOS(v uint64) TestOption {
	return func(b *builder) {
		if v == 0 {
			panic("systest: WithArbOS version must be positive")
		}
		panicAboveMaxDebugArbOS("WithArbOS", v)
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
// per value. Panics if no values are given, if a value is outside the test's
// MinArbOS and MaxArbOS range or above MaxDebugArbosVersionSupported, if combined
// with WithArbOS, or if applied twice.
func MatrixArbOS(vs ...uint64) TestOption {
	if len(vs) == 0 {
		panic("systest: MatrixArbOS requires at least one value")
	}
	seen := map[uint64]bool{}
	for _, v := range vs {
		if v == 0 {
			panic("systest: MatrixArbOS versions must be positive")
		}
		panicAboveMaxDebugArbOS("MatrixArbOS", v)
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
//
// Deprecated: Use MatrixValidatorKind.
func MatrixValidator(ks ...ValidatorKind) TestOption { return MatrixValidatorKind(ks...) }

// WithDA declares where the batch poster stores batch data, and every node reads it from there.
// It implies a parent chain. Panics if m is invalid, if applied twice, or if combined with MatrixDA.
func WithDA(m DAMode) TestOption {
	return func(b *builder) {
		if !m.Valid() {
			panic(fmt.Sprintf("systest: WithDA invalid mode %q", m))
		}
		if b.da.IsSome() {
			panic(fmt.Sprintf("systest: WithDA applied twice (existing=%q, new=%q)", b.da.Unwrap(), m))
		}
		if _, ok := b.dims[axisDA]; ok {
			panic(fmt.Sprintf("systest: WithDA(%q) conflicts with MatrixDA on same axis", m))
		}
		applyDA(b, m)
	}
}

// MatrixDA declares a matrix axis over DA modes. It implies a parent chain. Panics if no values
// are given, if combined with WithDA, or if applied twice.
func MatrixDA(ms ...DAMode) TestOption {
	if len(ms) == 0 {
		panic("systest: MatrixDA requires at least one value")
	}
	seen := map[DAMode]bool{}
	for _, m := range ms {
		if !m.Valid() {
			panic(fmt.Sprintf("systest: MatrixDA invalid mode %q", m))
		}
		if seen[m] {
			panic(fmt.Sprintf("systest: MatrixDA has duplicate value %q", m))
		}
		seen[m] = true
	}
	variants := mkDAAxis(ms)
	return func(b *builder) {
		if b.da.IsSome() {
			panic(fmt.Sprintf("systest: MatrixDA(...) conflicts with WithDA(%q) pin on same axis", b.da.Unwrap()))
		}
		if _, ok := b.dims[axisDA]; ok {
			panic("systest: MatrixDA(...) applied twice")
		}
		b.dims[axisDA] = variants
	}
}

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

// MinArbOS sets the lowest ArbOS version this test supports. A run that -systest.arbos
// or -systest.matrix.arbos pins below it skips. Panics if zero, if above
// MaxDebugArbosVersionSupported or MaxArbOS, or if applied twice.
func MinArbOS(v uint64) TestOption {
	return func(b *builder) {
		if v == 0 {
			panic("systest: MinArbOS version must be positive")
		}
		panicAboveMaxDebugArbOS("MinArbOS", v)
		if b.minArbOS != 0 {
			panic(fmt.Sprintf("systest: MinArbOS applied twice (existing=%d, new=%d)", b.minArbOS, v))
		}
		b.minArbOS = v
	}
}

// MaxArbOS sets the highest ArbOS version this test supports. A run that nothing pins
// moves down to it, and a run that a flag pins above it skips. Panics if zero, if
// applied twice, or if below MinArbOS.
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

func panicAboveMaxDebugArbOS(option string, v uint64) {
	if v > params.MaxDebugArbosVersionSupported {
		panic(fmt.Sprintf("systest: %s(%d) is above MaxDebugArbosVersionSupported (%d)", option, v, params.MaxDebugArbosVersionSupported))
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
// until after teardown, for Env.WaitForLog, Env.RequireNotLogged, and
// Env.LogCursor, which any goroutine may call. The level sets what's captured,
// not what's printed. The test runs alone, as with WithExclusive, because a
// record carries no scenario identity. Panics if applied twice.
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

// WithAddressFilter gives the sequencer an address filter. It's the old form of
// WithSequencer(AddressFilter()). Unlike that form, it may be given twice.
func WithAddressFilter() TestOption {
	return func(b *builder) { b.sequencer.addressFilter = true }
}

// WithSetup runs f after the nodes start and before the scenario, in the scenario's
// goroutine. Setups run in registration order, so a preset can carry the accounts or
// contracts its tests share. A failed setup fails the test like a failed scenario,
// and the scenario and its checks don't run.
func WithSetup(f func(*Env)) TestOption {
	return func(b *builder) { b.setups = append(b.setups, f) }
}

// WithCheck runs f after the scenario passes and after the harness's own checks. A
// failed check fails the test. The checks after it still run.
func WithCheck(f func(*Env)) TestOption {
	return func(b *builder) { b.checks = append(b.checks, func(e *Env) error { f(e); return nil }) }
}

// WithPostHook is WithCheck for a hook that returns its failure as an error.
//
// Deprecated: Use WithCheck, whose function fails through the Env as a scenario does.
func WithPostHook(h Hook) TestOption {
	return WithCheck(func(e *Env) { reportCheckErr(e.t, e, h(e)) })
}

// WithPreBuild runs p's start once per run, after the rollup deploys on the L1
// of a test that has one, and before the first L2 node is configured. Every
// matrix cell and Named registration gets its own resource. The scenario and the
// nodes' Config hooks read the result with p.Get.
//
// Cleanups registered on PreBuildEnv.T run after the nodes stop. A start that
// fails through T, panics, or returns after the time limit fails the run before
// any L2 node boots, and the cleanups registered so far still run. Panics if p is
// nil or applied twice.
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
	return func(b *builder) {
		b.checks = append(b.checks, func(e *Env) error {
			return arbtest.CheckPrestateTracer(e.Ctx, e.L2.execNode.Backend.BlockChain(), e.L2.Client.Client())
		})
	}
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

// WithExecConfigOverride mutates the execution config of every L2 node. It's
// shorthand for a WithNodeConfig hook that changes c.Exec.
//
// Deprecated: Use WithNodeConfig.
func WithExecConfigOverride(f func(*gethexec.Config)) TestOption {
	return WithNodeConfig(func(c *NodeConfig, _ *Env) { f(c.Exec) })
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

// WithNodeConfigOverride mutates the consensus config of every L2 node. It's
// shorthand for a WithNodeConfig hook that changes c.Node.
//
// Deprecated: Use WithNodeConfig.
func WithNodeConfigOverride(f func(*arbnode.Config)) TestOption {
	return WithNodeConfig(func(c *NodeConfig, _ *Env) { f(c.Node) })
}

// WithStackConfigOverride mutates the geth stack config of every L2 node. It's
// shorthand for a WithNodeConfig hook that changes c.Stack.
//
// Deprecated: Use WithNodeConfig.
func WithStackConfigOverride(f func(*node.Config)) TestOption {
	return WithNodeConfig(func(c *NodeConfig, _ *Env) { f(c.Stack) })
}

// WithChainConfigOverride mutates the L2 chain config (ArbOS chain params,
// code-size limits, …) before the chain is built. f runs once per L2 node per matrix cell,
// concurrently across cells — keep it stateless.
func WithChainConfigOverride(f func(*params.ChainConfig)) TestOption {
	return func(b *builder) { b.chainConfigOverrides = append(b.chainConfigOverrides, f) }
}

// WithRollupConfigOverride mutates the BOLD rollup's deploy config after the harness
// sets its defaults and the fast-confirmation fields. f runs once per run, concurrently
// across cells — keep it stateless. Implies WithL1.
func WithRollupConfigOverride(f func(*rollupgen.Config)) TestOption {
	return func(b *builder) { b.rollupConfigOverrides = append(b.rollupConfigOverrides, f) }
}

// WithL1 builds the test on a real parent chain (L1 + sequencer L2 with batch
// posting and inbox reading) instead of the default L2-only node, configured by
// opts. Calls accumulate. Options that need a parent chain imply WithL1. A test
// passes WithL1 when nothing else implies it, or to set opts.
func WithL1(opts ...L1Option) TestOption {
	return func(b *builder) {
		b.l1 = true
		for _, o := range opts {
			o(&b.l1Spec)
		}
	}
}

// L1Option sets one of the parent chain's own settings. Pass it to WithL1.
type L1Option func(*l1Spec)

// l1Spec is the parent chain's declared settings.
type l1Spec struct {
	requiredFork     containers.Option[forks.Fork]
	genesisOverrides map[string]any
	http             bool
}

// GenesisOverrides merges overrides into the external L1's genesis chain
// config, on top of the preset's forkScheduleOverrides in l1-forks.json. The
// test wins per key, and a nil value deletes the key. Later calls win per key
// too.
func GenesisOverrides(overrides map[string]any) L1Option {
	return func(s *l1Spec) {
		if s.genesisOverrides == nil {
			s.genesisOverrides = map[string]any{}
		}
		maps.Copy(s.genesisOverrides, overrides)
	}
}

// OverHTTP serves the external L1 at L1Handle.HTTPEndpoint for a process the
// test starts. A transaction sent there isn't mined, and the endpoint has no
// safe or finalized block.
func OverHTTP() L1Option {
	return func(s *l1Spec) { s.http = true }
}

// RequireFork skips the test unless NITRO_TEST_L1_FORK selects fork's preset.
// When the L1 fork can't be resolved, the test runs and fails when it builds
// the L1. Panics if another RequireFork names a different fork.
func RequireFork(fork forks.Fork) L1Option {
	return func(s *l1Spec) {
		if s.requiredFork.IsSome() && s.requiredFork.Unwrap() != fork {
			panic(fmt.Sprintf("systest: RequireFork(%s) conflicts with RequireFork(%s)",
				externall1.ForkName(fork), externall1.ForkName(s.requiredFork.Unwrap())))
		}
		s.requiredFork = containers.Some(fork)
	}
}

// WithL1GenesisOverrides is WithL1(GenesisOverrides(overrides)) under its older name.
//
// Deprecated: Use WithL1(GenesisOverrides(overrides)).
func WithL1GenesisOverrides(overrides map[string]any) TestOption {
	return WithL1(GenesisOverrides(overrides))
}

// WithL1HTTP is WithL1(OverHTTP()) under its older name.
//
// Deprecated: Use WithL1(OverHTTP()).
func WithL1HTTP() TestOption {
	return WithL1(OverHTTP())
}

// WithModuleRoot deploys the rollup on the machine in target/machines/<machine>, which every
// validating node then validates on. The machine has to be built before the test binary starts.
// Panics if empty or applied twice. Implies WithL1.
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

// RequireL1Fork is WithL1(RequireFork(fork)) under its older name.
//
// Deprecated: Use WithL1(RequireFork(fork)).
func RequireL1Fork(fork forks.Fork) TestOption {
	return WithL1(RequireFork(fork))
}

// WithMultiNode adds a follower configured by opts, the same as WithL1() plus
// WithFollower(opts...).
//
// Deprecated: Use WithL1 and WithFollower.
func WithMultiNode(opts ...FollowerOption) TestOption {
	return Compose(WithL1(), WithFollower(opts...))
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
// batches on the L2. It takes Config hooks but no roles. Requires WithL3.
func WithL3Follower(opts ...NodeOption) TestOption {
	return func(b *builder) {
		var f nodeSpec
		for _, o := range opts {
			o(&f)
		}
		b.l3Followers = append(b.l3Followers, f)
	}
}

// FollowerOption is NodeOption under its older name.
//
// Deprecated: Use NodeOption.
type FollowerOption = NodeOption

// FollowerNodeConfig is shorthand for a Config hook that changes c.Node.
//
// Deprecated: Use Config.
func FollowerNodeConfig(f func(*arbnode.Config, *Env)) FollowerOption {
	return Config(func(c *NodeConfig, e *Env) { f(c.Node, e) })
}

// FollowerExecConfig is shorthand for a Config hook that changes c.Exec.
//
// Deprecated: Use Config.
func FollowerExecConfig(f func(*gethexec.Config, *Env)) FollowerOption {
	return Config(func(c *NodeConfig, e *Env) { f(c.Exec, e) })
}

// FollowerStackConfig is shorthand for a Config hook that changes c.Stack.
//
// Deprecated: Use Config.
func FollowerStackConfig(f func(*node.Config, *Env)) FollowerOption {
	return Config(func(c *NodeConfig, e *Env) { f(c.Stack, e) })
}

// FollowerExecutionClientOnly is ExecutionClientOnly under its older name.
//
// Deprecated: Use ExecutionClientOnly.
func FollowerExecutionClientOnly() FollowerOption { return ExecutionClientOnly() }

// FollowerSequences is Sequences under its older name.
//
// Deprecated: Use Sequences.
func FollowerSequences() FollowerOption { return Sequences() }

// FollowerValidates is Validates under its older name.
//
// Deprecated: Use Validates.
func FollowerValidates() FollowerOption { return Validates() }

// WithValidation runs a block validator on the sequencer, the same as
// WithSequencer(Validates()).
//
// Deprecated: Use WithSequencer(Validates()).
func WithValidation() TestOption { return WithSequencer(Validates()) }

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
//
// Deprecated: Use WithValidatorKind.
func WithValidator(k ValidatorKind) TestOption { return WithValidatorKind(k) }

// WithChainTipBlockRecorder validates this test's hash cells on the chain-tip block recorder,
// which its path cells always use. Without it, hash cells use the legacy recorder.
//
// Deprecated: The harness picks the block recorder from the state scheme.
func WithChainTipBlockRecorder() TestOption {
	return func(b *builder) {
		if b.chainTipRecorder {
			panic("systest: WithChainTipBlockRecorder applied twice")
		}
		b.chainTipRecorder = true
	}
}

// WithStakingValidation adds a staking follower.
//
// Deprecated: Use WithFollower(Stakes()).
func WithStakingValidation() TestOption {
	return WithFollower(Stakes())
}

// WithFastConfirmation deploys the rollup with by as its AnyTrustFastConfirmer and
// the confirmation period out of reach, so only fast confirmation can move the
// confirmed assertion. Panics unless a node stakes. The no-argument form is the
// old one and means ValidatorConfirms, until by becomes a single parameter.
func WithFastConfirmation(by ...FastConfirmer) TestOption {
	if len(by) > 1 {
		panic("systest: WithFastConfirmation takes one FastConfirmer")
	}
	confirmer := ValidatorConfirms()
	if len(by) == 1 {
		confirmer = by[0]
	}
	return func(b *builder) {
		if b.fastConfirm.IsSome() {
			panic("systest: fast confirmation given twice")
		}
		b.fastConfirm = containers.Some(confirmer)
	}
}

// FastConfirmer is the rollup's AnyTrustFastConfirmer, which WithFastConfirmation takes.
type FastConfirmer struct {
	safe        bool
	extraOwners int
}

// ValidatorConfirms is the first staking node's validator.
func ValidatorConfirms() FastConfirmer {
	return FastConfirmer{}
}

// SafeConfirms is a Safe owned by every staking node's validator and extraOwners
// more accounts that have no node, with a threshold of every owner. The extra
// owners continue the ValidatorN accounts after the staking nodes. extraOwners
// above zero keeps the quorum out of reach.
func SafeConfirms(extraOwners int) FastConfirmer {
	if extraOwners < 0 {
		panic(fmt.Sprintf("systest: SafeConfirms(%d) needs zero or more extra owners", extraOwners))
	}
	return FastConfirmer{safe: true, extraOwners: extraOwners}
}

// WithSafeFastConfirmation makes a Safe of two staking followers the fast
// confirmer. It adds the second follower, which only resolves assertions. Another
// staking node has to post them.
//
// Deprecated: Use WithFastConfirmation(SafeConfirms(0)), and declare the second
// staker with WithFollower(Stakes()).
func WithSafeFastConfirmation() TestOption {
	return Compose(WithFastConfirmation(SafeConfirms(0)), WithFollower(Stakes(), Config(resolveNodes)))
}

// WithSafeFastConfirmationWithoutQuorum makes the fast confirmer a Safe with one
// owner more than the staking nodes.
//
// Deprecated: Use WithFastConfirmation(SafeConfirms(1)).
func WithSafeFastConfirmationWithoutQuorum() TestOption {
	return WithFastConfirmation(SafeConfirms(1))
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
