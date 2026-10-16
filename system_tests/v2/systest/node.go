// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
)

// WithSequencer configures env.L2, the sequencer every test has. Its options
// accumulate across calls. Panics on Sequences or ExecutionClientOnly, which only
// a follower takes.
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
	}
}

// WithFollower adds a follower, an L2 node that syncs the sequencer's chain from the
// parent chain's inbox, in env.Followers order. Panics unless the test passes WithL1
// or an option that implies it.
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

// nodeSpec is one L2 node's declared roles and config mutators.
type nodeSpec struct {
	node  []func(*arbnode.Config, *Env)
	exec  []func(*gethexec.Config, *Env)
	stack []func(*node.Config, *Env)

	execClientOnly bool
	validates      bool
	sequences      bool
}

func (s nodeSpec) customized() bool {
	return len(s.node)+len(s.exec)+len(s.stack) > 0 || s.execClientOnly || s.validates || s.sequences
}

// Validates runs a block validator on this node against the test binary's shared
// valnode for the test's validator kind. After the scenario, the harness waits for
// the node to validate every message the scenario produced. Implies WithL1.
func Validates() NodeOption {
	return func(s *nodeSpec) { setRole(&s.validates, "Validates") }
}

// Sequences makes a follower a second sequencer, with its batch poster off.
// Followers only.
func Sequences() NodeOption {
	return func(s *nodeSpec) { setRole(&s.sequences, "Sequences") }
}

// ExecutionClientOnly connects a follower's consensus node to its execution node
// through the plain ExecutionClient interface. Followers only. Conflicts with
// Validates and Sequences, because that interface can't record blocks or sequence.
func ExecutionClientOnly() NodeOption {
	return func(s *nodeSpec) { setRole(&s.execClientOnly, "ExecutionClientOnly") }
}

func setRole(role *bool, name string) {
	if *role {
		panic("systest: " + name + " given twice to one node")
	}
	*role = true
}
