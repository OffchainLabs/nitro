// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

// WithSequencer configures env.L2, the sequencer every test has. Its options
// accumulate across calls. Panics on `Sequences`, `ExecutionClientOnly`, `StartsLater`,
// `ExpectsFatal`, or `ParentChainOnly`, which only a follower takes.
func WithSequencer(opts ...NodeOption) TestOption {
	return func(b *builder) {
		for _, o := range opts {
			o(&b.sequencer)
		}
		if b.sequencer.sequences {
			panic("systest: Sequences is for followers; the sequencer always sequences")
		}
		if b.sequencer.execClientOnly {
			panic("systest: ExecutionClientOnly is for followers")
		}
		if b.sequencer.startsLater {
			panic("systest: StartsLater is for followers")
		}
		if b.sequencer.expectsFatal {
			panic("systest: ExpectsFatal is for followers")
		}
		if b.sequencer.parentChainOnly {
			panic("systest: ParentChainOnly is for followers")
		}
	}
}

// WithFollower adds a follower, an L2 node that syncs the sequencer's chain, in
// env.Followers order. The follower reads the parent chain's inbox, or the
// sequencer's feed when the test has no parent chain. A Config hook can change the feed URL.
func WithFollower(opts ...NodeOption) TestOption {
	return func(b *builder) {
		var f nodeSpec
		for _, o := range opts {
			o(&f)
		}
		b.followers = append(b.followers, f)
	}
}

// NodeOption gives one node a role, such as validating or sequencing, or a config
// change. Giving one node the same role twice panics.
type NodeOption func(*nodeSpec)

// nodeSpec is one L2 node's declared roles and Config hooks.
type nodeSpec struct {
	config []func(*NodeConfig, *Env)

	execClientOnly     bool
	validates          bool
	validatesOnRequest bool
	stakes             bool
	sequences          bool
	startsLater        bool
	addressFilter      bool
	parentChainFaults  bool
	expectsFatal       bool
	parentChainOnly    bool
}

func (s nodeSpec) customized() bool {
	return len(s.config) > 0 || s.execClientOnly || s.validates || s.validatesOnRequest || s.sequences || s.startsLater || s.addressFilter || s.parentChainFaults || s.expectsFatal ||
		s.parentChainOnly
}

func (s nodeSpec) usesValnode() bool {
	return s.validates || s.validatesOnRequest
}

// Validates runs a block validator on this node against the test binary's shared
// valnode for the test's validator kind. After the scenario, the harness waits for
// the node to validate every message the scenario produced. Implies WithL1.
func Validates() NodeOption {
	return func(s *nodeSpec) {
		if s.stakes {
			panic(stakesValidates)
		}
		setRole(&s.validates, "Validates")
	}
}

// ValidatesOnRequest connects this node to the shared valnode without running a block
// validator. The scenario validates chosen messages with ValidateMessage or reads
// ValidationInputsAt. The harness checks nothing after the scenario. Implies WithL1.
func ValidatesOnRequest() NodeOption {
	return func(s *nodeSpec) { setRole(&s.validatesOnRequest, "ValidatesOnRequest") }
}

// Stakes runs a BOLD staker on this node, which also validates, so Validates beside
// it is a role given twice. Staking nodes post from the parent-chain accounts
// Validator, Validator2, and on, the sequencer first and then followers in
// WithFollower order. After the scenario, the harness waits for a staked assertion.
// A strategy or interval is production config, set through Config. Implies WithL1.
func Stakes() NodeOption {
	return func(s *nodeSpec) {
		setRole(&s.stakes, "Stakes")
		if s.validates {
			panic(stakesValidates)
		}
		s.validates = true
	}
}

const stakesValidates = "systest: Validates given twice to one node, because Stakes implies Validates"

// Sequences makes a follower a second sequencer, with its batch poster off.
// Followers only.
func Sequences() NodeOption {
	return func(s *nodeSpec) { setRole(&s.sequences, "Sequences") }
}

// ExecutionClientOnly connects a follower's consensus node to its execution node
// through the plain ExecutionClient interface. Followers only. Conflicts with
// Validates, ValidatesOnRequest, and Sequences, because that interface can't record
// blocks or sequence.
func ExecutionClientOnly() NodeOption {
	return func(s *nodeSpec) { setRole(&s.execClientOnly, "ExecutionClientOnly") }
}

// StartsLater leaves a follower stopped until the scenario calls its Start, which the
// scenario has to do before returning. The follower counts toward the test's weight
// throughout. Until Start, its handle's clients and nodes are nil, including in the
// Config of a follower declared after it. Followers only.
func StartsLater() NodeOption {
	return func(s *nodeSpec) { setRole(&s.startsLater, "StartsLater") }
}

// AddressFilter turns on transaction filtering on this node, starting from an
// empty list that the node's SetFilteredAddresses replaces.
func AddressFilter() NodeOption {
	return func(s *nodeSpec) { setRole(&s.addressFilter, "AddressFilter") }
}

// ParentChainFaults lets the scenario inject faults into this node's parent-chain
// client and blob reader through h.ParentChainFaults(). Implies WithL1.
func ParentChainFaults() NodeOption {
	return func(s *nodeSpec) { setRole(&s.parentChainFaults, "ParentChainFaults") }
}

// ExpectsFatal sends this follower's consensus fatals to `WaitForFatal` instead of failing the
// scenario. A failed start counts as a fatal and leaves the handle without usable clients.
func ExpectsFatal() NodeOption {
	return func(s *nodeSpec) { setRole(&s.expectsFatal, "ExpectsFatal") }
}

// ParentChainOnly makes a follower read only the parent chain. On arb-reth, the follower's blocks
// are checked only by `WaitForFollowersSync` and, up to the last posted batch, after the scenario.
// Followers only. Conflicts with `Sequences`, because a sequencing follower also gets messages
// through the sequencer coordinator. Implies `WithL1`.
func ParentChainOnly() NodeOption {
	return func(s *nodeSpec) { setRole(&s.parentChainOnly, "ParentChainOnly") }
}

// Config changes this node's configuration before the node starts. f runs after the
// harness's defaults, the node's roles, and every WithNodeConfig hook, and can
// change their settings, such as a staker's strategy or a validator's valnode URL.
// A hook that changes a switch the roles set, such as Node.Staker.Enable or a
// follower's Exec.Sequencer.Enable, fails the build with the option to use instead.
// f's Env has env.L1, nil without a parent chain, and every WithPreBuild result. A
// follower's Env also has env.L2 and the followers declared before it. f runs once
// per node in every matrix cell, concurrently across cells.
//
// The node runs on a copy of Node and Exec taken after f returns. The copy drops
// anything f sets in an unexported field, so f should set exported fields only.
func Config(f func(*NodeConfig, *Env)) NodeOption {
	return func(s *nodeSpec) { s.config = append(s.config, f) }
}

// WithNodeConfig changes the configuration of every L2 node, the sequencer and each
// follower, before each node's own Config hooks run. f follows Config's rules. For
// the sequencer, f sees env.L2 nil.
func WithNodeConfig(f func(*NodeConfig, *Env)) TestOption {
	return func(b *builder) { b.nodeConfig = append(b.nodeConfig, f) }
}

func setRole(role *bool, name string) {
	if *role {
		panic("systest: " + name + " given twice to one node")
	}
	*role = true
}
