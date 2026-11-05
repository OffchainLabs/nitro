// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/util/containers"
)

// Scenario is a test function. Fails the test via env assertions.
type Scenario func(*Env)

// checkFunc runs after the scenario completed without a fatal assertion (runtime.Goexit).
// Returns an error which the runner reports via t.Errorf, so siblings still
// attempt and failures aggregate at the end of the run. Scenario failures
// (Goexit) skip all checks. Distinct from Scenario: the type system
// prevents passing a Scenario where a checkFunc is expected (and vice versa).
type checkFunc func(*Env) error

// weight is how many scheduler slots a scenario consumes, derived from its
// topology and capabilities (see specWeight). Never set directly.
type weight int

const (
	weightLight  weight = iota + 1 // L2-only, single node
	weightMedium                   // L1 + L2
	weightHeavy                    // multi-node
	weightMax                      // any validating run, or more than one follower
)

// specWeight projects a topology onto a scheduler-slot cost.
func specWeight(topology Topology) weight {
	switch topology {
	case TopologyL1L2:
		return weightMedium
	case TopologyMultiNode:
		return weightHeavy
	}
	return weightLight
}

// StateScheme is the geth trie storage backend.
type StateScheme string

const (
	StateSchemeHash StateScheme = "hash"
	StateSchemePath StateScheme = "path"
)

// Valid reports whether s is a known state scheme.
func (s StateScheme) Valid() bool {
	switch s {
	case StateSchemeHash, StateSchemePath:
		return true
	}
	return false
}

// DBEngine is the geth chain-data persistence backend.
type DBEngine string

const (
	DBEnginePebble   DBEngine = "pebble"
	DBEngineLevelDB  DBEngine = "leveldb"
	DBEngineInMemory DBEngine = "in-memory"
)

// Valid reports whether e is a known db engine.
func (e DBEngine) Valid() bool {
	switch e {
	case DBEnginePebble, DBEngineLevelDB, DBEngineInMemory:
		return true
	}
	return false
}

// DAMode is where the batch poster stores batch data.
type DAMode string

const (
	DAOnchain     DAMode = "onchain"     // the parent chain, as calldata or blobs
	DAAnyTrust    DAMode = "anytrust"    // a one-member AnyTrust committee storing local files
	DAReferenceDA DAMode = "referenceda" // a ReferenceDA provider signing with the Sequencer account's key
)

// Valid reports whether m is a known DA mode.
func (m DAMode) Valid() bool {
	switch m {
	case DAOnchain, DAAnyTrust, DAReferenceDA:
		return true
	}
	return false
}

// Topology is the node layout that a test's nodes imply. It sets the test's weight.
type Topology int

const (
	TopologyL2Only    Topology = iota // L2-only sequencer, no parent chain
	TopologyL1L2                      // L1 + sequencer L2 (batch posting + inbox reading)
	TopologyMultiNode                 // sequencer L2 + follower L2, plus L1 when the test has a parent chain
)

// Spec is the resolved per-variant config. Scenarios receive it by value on
// Env.Spec, so any mutation is local to that scenario and affects nothing else.
type Spec struct {
	Name         string
	Weight       weight
	ArbOSVersion containers.Option[uint64]
	StateScheme  containers.Option[StateScheme]
	DBEngine     containers.Option[DBEngine]
	DA           DAMode
	Category     string
	Topology     Topology
	// L3 builds an L3 sequencer on the L2 (WithL3).
	L3 bool
	// Timeout is the per-scenario wall-clock backstop. 0 = use the runner default.
	Timeout time.Duration
	// Exclusive runs the test with no other scheduled test running.
	Exclusive bool
	// LogCapture, when set, records the process's log output at that level or above
	// for the test's Env. It implies Exclusive.
	LogCapture containers.Option[slog.Level]
	// SkipChainOwner skips making the Owner account a chain owner during setup.
	SkipChainOwner bool
	// ExposeRPC exposes HTTP+WS on the L2 stack, populating L2Handle.HTTPClient/WSClient
	// (Off by default — tests use the in-process Client).
	ExposeRPC bool
	// arbOSInit seeds ArbOS init params into the L2 genesis. Nil = defaults.
	arbOSInit *params.ArbOSInit
	// l1GenesisOverrides merges into the external L1's genesis chain config.
	l1GenesisOverrides map[string]any
	l1HTTP             bool
	parentChain        bool
	// moduleRoot names the target/machines directory the rollup deploys on. Empty means the
	// `latest` machine.
	moduleRoot string
	// Validate requests block validation for this node.
	Validate           bool
	validatesOnRequest bool
	// validator is None when no node in the test validates.
	validator containers.Option[ValidatorKind]
	// ChainTipRecorder puts every validating node on the chain-tip block recorder. A validating
	// path cell always has it, because the legacy recorder requires hash.
	ChainTipRecorder bool
	// fastConfirm picks the rollup's AnyTrustFastConfirmer. Any confirmer
	// stretches the confirmation period out of reach, so only
	// fast confirmation can advance the confirmed assertion.
	fastConfirm containers.Option[FastConfirmer]
	// stakers counts the declared staking nodes, which post from Validator,
	// Validator2, and on.
	stakers int
	// FollowerExec is the external exec client binary the follower runs on,
	// attached over RPC. Empty = in-process geth.
	FollowerExec string
}
