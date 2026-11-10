// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"fmt"
	"log/slog"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
)

// builder is the mutable state collected by TestOptions during Test.
// Pinned axes use containers.Option: None = unpinned. Matrix expansion pins them per cell.
type builder struct {
	name     string // Named() override, else derived from the scenario func
	scenario Scenario
	pkgPath  string // import path of the suite package that registered the test

	l1      bool
	l3      bool
	timeout time.Duration // 0 = use the runner default

	arbOS       containers.Option[uint64]
	stateScheme containers.Option[StateScheme]
	dbEngine    containers.Option[DBEngine]
	da          containers.Option[DAMode]

	category string

	minArbOS      uint64
	maxArbOS      uint64
	upgradesArbOS uint64
	arbOSInit     *params.ArbOSInit

	skipStateSchemes []StateScheme
	skipOnRace       bool
	skipChainOwner   bool
	exposeRPC        bool
	exclusive        bool
	logCapture       containers.Option[slog.Level]

	l1Spec               l1Spec
	moduleRoot           string
	validator            containers.Option[ValidatorKind]
	fastConfirm          containers.Option[FastConfirmer]
	followerExec         string
	skipExternalFollower bool
	execClient           execClient
	rethSkip             string

	setups []func(*Env)
	checks []checkFunc
	dims   map[axis][]axisVariant

	nodeConfig            []func(*NodeConfig, *Env)
	initDataOverrides     []func(*arbtest.BlockchainTestInfo)
	chainConfigOverrides  []func(*params.ChainConfig)
	rollupConfigOverrides []func(*rollupgen.Config)
	sequencer             nodeSpec
	followers             []nodeSpec
	l3Followers           []nodeSpec
	l3RollupConfig        []func(*rollupgen.Config)
	preBuilds             []preBuilder
	coordinator           *coordinatorSpec
}

func newBuilder() *builder {
	return &builder{category: defaultCategory, dims: map[axis][]axisVariant{}}
}

// clone drops dims: the result is one cell of the matrix, already collapsed.
func (b *builder) clone() *builder {
	out := *b
	if len(b.skipStateSchemes) > 0 {
		out.skipStateSchemes = append([]StateScheme{}, b.skipStateSchemes...)
	}
	if len(b.setups) > 0 {
		out.setups = append([]func(*Env){}, b.setups...)
	}
	if len(b.checks) > 0 {
		out.checks = append([]checkFunc{}, b.checks...)
	}
	if len(b.nodeConfig) > 0 {
		out.nodeConfig = append([]func(*NodeConfig, *Env){}, b.nodeConfig...)
	}
	if len(b.initDataOverrides) > 0 {
		out.initDataOverrides = append([]func(*arbtest.BlockchainTestInfo){}, b.initDataOverrides...)
	}
	if len(b.chainConfigOverrides) > 0 {
		out.chainConfigOverrides = append([]func(*params.ChainConfig){}, b.chainConfigOverrides...)
	}
	if len(b.rollupConfigOverrides) > 0 {
		out.rollupConfigOverrides = append([]func(*rollupgen.Config){}, b.rollupConfigOverrides...)
	}
	if len(b.followers) > 0 {
		out.followers = append([]nodeSpec{}, b.followers...)
	}
	if len(b.l3Followers) > 0 {
		out.l3Followers = append([]nodeSpec{}, b.l3Followers...)
	}
	if len(b.l3RollupConfig) > 0 {
		out.l3RollupConfig = append([]func(*rollupgen.Config){}, b.l3RollupConfig...)
	}
	if len(b.preBuilds) > 0 {
		out.preBuilds = append([]preBuilder{}, b.preBuilds...)
	}
	out.dims = map[axis][]axisVariant{}
	return &out
}

// validate runs cross-field invariant checks that a single TestOption can't
// express — they must see the final state after all options, in any order.
func (b *builder) validate() {
	if b.maxArbOS != 0 && b.minArbOS > b.maxArbOS {
		panic(fmt.Sprintf("systest: MinArbOS(%d) > MaxArbOS(%d)", b.minArbOS, b.maxArbOS))
	}
	for _, v := range b.declaredArbOS() {
		if v < b.minArbOS {
			panic(fmt.Sprintf("systest: ArbOS %d is below MinArbOS(%d)", v, b.minArbOS))
		}
		if b.maxArbOS != 0 && v > b.maxArbOS {
			panic(fmt.Sprintf("systest: ArbOS %d is above MaxArbOS(%d)", v, b.maxArbOS))
		}
		if b.upgradesArbOS != 0 && b.upgradesArbOS <= v {
			panic(fmt.Sprintf("systest: UpgradesArbOS(%d) is not above the test's ArbOS %d", b.upgradesArbOS, v))
		}
	}
	if b.upgradesArbOS != 0 && b.upgradesArbOS <= b.minArbOS {
		panic(fmt.Sprintf("systest: UpgradesArbOS(%d) is not above MinArbOS(%d)", b.upgradesArbOS, b.minArbOS))
	}
	if b.validator.IsSome() && !b.usesValnode() {
		panic("systest: WithValidatorKind requires a validating node")
	}
	if _, ok := b.dims[axisValidator]; ok && !b.usesValnode() {
		panic("systest: MatrixValidatorKind requires a validating node")
	}
	for _, n := range append([]nodeSpec{b.sequencer}, b.followers...) {
		if n.validates && n.validatesOnRequest {
			panic("systest: Validates conflicts with ValidatesOnRequest, which runs no block validator")
		}
	}
	for _, f := range b.followers {
		if f.validatesOnRequest && f.execClientOnly {
			panic("systest: ValidatesOnRequest conflicts with ExecutionClientOnly, whose consensus has no execution recorder")
		}
		if f.validates && f.execClientOnly {
			role := "Validates"
			if f.stakes {
				role = "Stakes"
			}
			panic("systest: " + role + " conflicts with ExecutionClientOnly, whose consensus has no execution recorder")
		}
		if f.sequences && f.execClientOnly {
			panic("systest: Sequences conflicts with ExecutionClientOnly, whose consensus has no sequencer")
		}
		if f.sequences && f.parentChainOnly {
			panic("systest: Sequences conflicts with ParentChainOnly, because a sequencing follower also gets messages through the sequencer coordinator")
		}
	}
	if b.validates() && slices.ContainsFunc(b.followers, func(f nodeSpec) bool { return f.expectsFatal }) {
		panic("systest: ExpectsFatal conflicts with Validates and Stakes on any node, because the checks after the scenario need every node running")
	}
	if b.fastConfirm.IsSome() && b.stakers() == 0 {
		panic("systest: fast confirmation requires a staking node; give a node systest.Stakes()")
	}
	if b.l3 && !b.hasParentChain() {
		panic("systest: WithL3 requires a parent chain; add systest.WithL1()")
	}
	if len(b.l3Followers) > 0 && !b.l3 {
		panic("systest: WithL3Follower requires WithL3")
	}
	if len(b.l3RollupConfig) > 0 && !b.l3 {
		panic("systest: WithL3RollupConfigOverride requires WithL3")
	}
	for _, f := range b.l3Followers {
		if f.usesValnode() || f.sequences || f.execClientOnly || f.startsLater || f.addressFilter || f.stakes || f.expectsFatal || f.parentChainOnly {
			panic("systest: WithL3Follower takes only Config hooks, not roles")
		}
	}
}

// hasParentChain reports whether the test asked for a parent chain, or for anything that
// needs one.
func (b *builder) hasParentChain() bool {
	return b.l1 || b.usesValnode() || b.injectsParentChainFaults() || anyParentChainOnly(b.followers) ||
		len(b.rollupConfigOverrides) > 0 || b.moduleRoot != "" || b.da.IsSome() || len(b.dims[axisDA]) > 0
}

// topology isn't stored, because a reth cell adds a follower after Test registers the test.
func (b *builder) topology() Topology {
	switch {
	case len(b.followers) > 0:
		return TopologyMultiNode
	case b.hasParentChain():
		return TopologyL1L2
	}
	return TopologyL2Only
}

func (b *builder) injectsParentChainFaults() bool {
	return b.sequencer.parentChainFaults || slices.ContainsFunc(b.followers, func(f nodeSpec) bool { return f.parentChainFaults })
}

// validates reports whether any node in this test runs block validation, staking
// nodes included.
func (b *builder) validates() bool {
	return b.sequencer.validates || slices.ContainsFunc(b.followers, func(f nodeSpec) bool { return f.validates })
}

// usesValnode reports whether any node connects to a valnode, with or without a block validator.
func (b *builder) usesValnode() bool {
	return b.sequencer.usesValnode() || slices.ContainsFunc(b.followers, nodeSpec.usesValnode)
}

// harnessChecks returns the checks the test's nodes imply, in the order they run.
func (b *builder) harnessChecks() []checkFunc {
	var checks []checkFunc
	if slices.ContainsFunc(b.followers, func(f nodeSpec) bool { return f.startsLater }) {
		checks = append(checks, requireStarted)
	}
	if b.validates() {
		checks = append(checks, validateToHead)
	}
	if b.stakers() > 0 {
		checks = append(checks, verifyStaked)
	}
	if b.followerExec != "" {
		checks = append(checks, (*Env).waitFollowersSynced)
	}
	return checks
}

// stakers counts the declared staking nodes.
func (b *builder) stakers() int {
	n := 0
	if b.sequencer.stakes {
		n++
	}
	for _, f := range b.followers {
		if f.stakes {
			n++
		}
	}
	return n
}

func (b *builder) resolvedValidator() containers.Option[ValidatorKind] {
	if !b.usesValnode() {
		return containers.None[ValidatorKind]()
	}
	return containers.Some(b.validator.UnwrapOr(ValidatorJIT))
}

// usesChainTipRecorder reports whether this cell validates on the chain-tip block recorder. Call
// it after mergeParams, so an unpinned scheme has resolved to the cell's.
func (b *builder) usesChainTipRecorder() bool {
	return b.usesValnode() && b.stateScheme.UnwrapOr("") == StateSchemePath
}

func (b *builder) shouldSkip(sp scheduleParams) (reason string, optedOut bool) {
	optOut := b.optOutReason(sp)
	// A conflict is reported first, because the opt-out's suggested fix wouldn't run the test.
	if conflict := b.conflictReason(sp); conflict != "" {
		return conflict, optOut != ""
	}
	return optOut, optOut != ""
}

// optOutReason is the skip a test asks for itself, unlike a conflict with the run's params.
func (b *builder) optOutReason(sp scheduleParams) string {
	if raceEnabled && b.skipOnRace {
		return "skipped under -race"
	}
	if scheme := b.resolvedStateScheme(sp); slices.Contains(b.skipStateSchemes, scheme) {
		return fmt.Sprintf("incompatible with state scheme %q", scheme)
	}
	if sp.Quarantine == quarantineSkip && isQuarantined(b.name) {
		return "quarantined as flaky; runs with -systest.flaky"
	}
	if b.skipExternalFollower && b.rethSkip != "" {
		return b.rethSkip
	}
	return ""
}

func (b *builder) conflictReason(sp scheduleParams) string {
	if !b.skipExternalFollower && b.rethSkip != "" {
		return b.rethSkip
	}
	if b.followerExec != "" && b.highestArbOS() > arbRethMaxArbOS {
		return fmt.Sprintf("arb-reth supports ArbOS %d and earlier", arbRethMaxArbOS)
	}
	if b.arbOS.IsSome() && sp.ArbOS.IsSome() && sp.ArbOS.Unwrap() != b.arbOS.Unwrap() {
		return fmt.Sprintf("ArbOS %d conflicts with ArbOS pin %d", b.arbOS.Unwrap(), sp.ArbOS.Unwrap())
	}
	effective := b.arbOS.UnwrapOr(sp.ArbOS.UnwrapOr(defaultArbOSVersion()))
	if b.minArbOS > 0 && effective < b.minArbOS {
		return fmt.Sprintf("requires ArbOS>=%d, got %d", b.minArbOS, effective)
	}
	if b.maxArbOS > 0 && effective > b.maxArbOS {
		return fmt.Sprintf("requires ArbOS<=%d, got %d", b.maxArbOS, effective)
	}
	if b.stateScheme.IsSome() && sp.StateScheme.IsSome() && b.stateScheme.Unwrap() != sp.StateScheme.Unwrap() {
		return fmt.Sprintf("state scheme %q conflicts with state scheme pin %q", b.stateScheme.Unwrap(), sp.StateScheme.Unwrap())
	}
	if b.dbEngine.IsSome() && sp.DBEngine.IsSome() && b.dbEngine.Unwrap() != sp.DBEngine.Unwrap() {
		return fmt.Sprintf("db engine %q conflicts with db engine pin %q", b.dbEngine.Unwrap(), sp.DBEngine.Unwrap())
	}
	if b.l1Spec.requiredFork.IsSome() {
		want := b.l1Spec.requiredFork.Unwrap()
		// An unresolvable L1 fork fails the test in createL1Chain. A skip would hide the bad
		// value. A panic here would stop every test in the binary.
		if got, err := externall1.ForkFromEnv(); err == nil && got != want {
			return fmt.Sprintf("requires the %s L1 preset, got %s", externall1.ForkName(want), externall1.ForkName(got))
		}
	}
	if !sp.categoryEnabled(b.category) {
		return fmt.Sprintf("category %q not enabled", b.category)
	}
	return ""
}

// resolvedStateScheme is the scheme this test will actually run under:
// test pin (or matrix cell) → params pin → hash.
func (b *builder) resolvedStateScheme(sp scheduleParams) StateScheme {
	return b.stateScheme.UnwrapOr(sp.resolvedScheme())
}

// highestArbOS is the newest ArbOS version a run reaches. Call it after `mergeParams`.
func (b *builder) highestArbOS() uint64 {
	return max(b.arbOS.UnwrapOr(defaultArbOSVersion()), b.minArbOS, b.upgradesArbOS)
}

func defaultArbOSVersion() uint64 {
	return params.MaxDebugArbosVersionSupported
}

// declaredArbOS returns the versions the test's own WithArbOS or MatrixArbOS runs it at.
func (b *builder) declaredArbOS() []uint64 {
	if b.arbOS.IsSome() {
		return []uint64{b.arbOS.Unwrap()}
	}
	var out []uint64
	for _, variant := range b.dims[axisArbOS] {
		var cell builder
		variant.apply(&cell)
		out = append(out, cell.arbOS.Unwrap())
	}
	return out
}

// ceilingBelowDefault reports whether MaxArbOS moves a run that nothing pins. A floor never moves
// one, because the default is the highest version MinArbOS accepts.
func (b *builder) ceilingBelowDefault() bool {
	return b.maxArbOS != 0 && b.maxArbOS < defaultArbOSVersion()
}

// raceEnabled reports whether the binary was built with the race detector.
// Read once from build settings, so no build-tagged files are needed.
var raceEnabled = func() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		panic("systest: debug.ReadBuildInfo() unavailable; cannot determine -race build")
	}
	for _, s := range info.Settings {
		if s.Key == "-race" {
			return s.Value == "true"
		}
	}
	return false
}()

// mergeParams fills unpinned axes from params and defaults. Matrix axes are handled in expansion.
func (b *builder) mergeParams(sp scheduleParams) {
	if b.arbOS.IsNone() {
		b.arbOS = sp.ArbOS
	}
	if b.arbOS.IsNone() && b.ceilingBelowDefault() {
		b.arbOS = containers.Some(b.maxArbOS)
	}
	if b.stateScheme.IsNone() {
		b.stateScheme = containers.Some(sp.resolvedScheme())
	}
	if b.dbEngine.IsNone() {
		b.dbEngine = sp.DBEngine
	}
}

// weight returns how many scheduler slots the run takes, one per node. A validating run takes
// `weightMax`, because validation saturates cores, and so does a run with a second follower.
func (b *builder) weight() weight {
	if b.validates() || len(b.followers) > 1 {
		return weightMax
	}
	w := weightLight + weight(len(b.followers))
	if b.hasParentChain() {
		w++
	}
	if b.l3 {
		w += weight(1 + len(b.l3Followers))
	}
	return min(w, weightMax)
}

func (b *builder) freeze(nameSuffix string) Spec {
	name := b.name
	if nameSuffix != "" {
		name = name + "/" + nameSuffix
	}
	return Spec{
		Name:               name,
		Weight:             b.weight(),
		ArbOSVersion:       b.arbOS,
		StateScheme:        b.stateScheme,
		DBEngine:           b.dbEngine,
		DA:                 b.da.UnwrapOr(DAOnchain),
		Category:           b.category,
		Topology:           b.topology(),
		L3:                 b.l3,
		Timeout:            b.timeout,
		Exclusive:          b.exclusive || b.logCapture.IsSome(), // A capture can't tell a concurrent test's records from its own.
		LogCapture:         b.logCapture,
		SkipChainOwner:     b.skipChainOwner,
		ExposeRPC:          b.exposeRPC,
		arbOSInit:          b.arbOSInit,
		l1GenesisOverrides: b.l1Spec.genesisOverrides,
		l1HTTP:             b.l1Spec.http,
		parentChain:        b.hasParentChain(),
		moduleRoot:         b.moduleRoot,
		Validate:           b.sequencer.validates,
		validatesOnRequest: b.sequencer.validatesOnRequest,
		validator:          b.resolvedValidator(),
		ChainTipRecorder:   b.usesChainTipRecorder(),
		fastConfirm:        b.fastConfirm,
		stakers:            b.stakers(),
		FollowerExec:       b.followerExec,
		execClient:         b.execClient,
	}
}

// derivedName extracts a test name from a scenario func or TestCase factory:
// strips the package path and "testRun" prefix, then uppercases the first letter.
//
//	github.com/.../pkg.testRunTransfer -> "Transfer"
//	github.com/.../pkg.fooBar          -> "FooBar"
//
// Reflection is a convenience fallback. Prefer Named("X") for refactor-safety.
func derivedName(fn any) string {
	pc := reflect.ValueOf(fn).Pointer()
	full := runtime.FuncForPC(pc).Name()
	if i := strings.LastIndex(full, "/"); i >= 0 {
		full = full[i+1:]
	}
	if i := strings.Index(full, "."); i >= 0 {
		full = full[i+1:]
	}
	full = strings.TrimPrefix(full, "testRun")
	// A remaining dot means a closure or method value (pkg.fn.func1, pkg.T.M):
	// no derivable name.
	if full == "" || strings.Contains(full, ".") {
		panic("systest: func has no derivable name (bare 'testRun', a closure, or a method value); name it testRunX, or register it with Test and systest.Named(...)")
	}
	runes := []rune(full)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}
