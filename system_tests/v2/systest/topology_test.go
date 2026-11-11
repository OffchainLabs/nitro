// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

type Topology int

const (
	TopologyL2Only    Topology = iota // L2-only sequencer, no parent chain
	TopologyL1L2                      // L1 + sequencer L2 (batch posting + inbox reading)
	TopologyMultiNode                 // sequencer L2 + follower L2, plus L1 when the test has a parent chain
)

func (b *builder) topology() Topology {
	switch {
	case len(b.followers) > 0:
		return TopologyMultiNode
	case b.hasParentChain():
		return TopologyL1L2
	}
	return TopologyL2Only
}
