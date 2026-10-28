// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"reflect"
	"testing"
)

func TestNodeOptionPanics(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		want string
	}{
		{"role twice on one node", []TestOption{WithL1(), WithFollower(Sequences(), Sequences())}, "Sequences given twice to one node"},
		{"role twice across WithSequencer calls", []TestOption{WithSequencer(Validates()), WithSequencer(Validates())}, "Validates given twice to one node"},
		{"AddressFilter twice", []TestOption{WithSequencer(AddressFilter()), WithSequencer(AddressFilter())}, "AddressFilter given twice to one node"},
		{"AddressFilter on an L3 follower", []TestOption{WithL1(), WithL3(), WithL3Follower(AddressFilter())}, "WithL3Follower takes only Config hooks"},
		{"Sequences on the sequencer", []TestOption{WithSequencer(Sequences())}, "Sequences is for followers"},
		{"ExecutionClientOnly on the sequencer", []TestOption{WithSequencer(ExecutionClientOnly())}, "ExecutionClientOnly is for followers"},
		{"ExecutionClientOnly with Validates", []TestOption{WithFollower(Validates(), ExecutionClientOnly())}, "Validates conflicts with ExecutionClientOnly"},
		{"ExecutionClientOnly with Sequences", []TestOption{WithL1(), WithFollower(Sequences(), ExecutionClientOnly())}, "Sequences conflicts with ExecutionClientOnly"},
		{"ValidatesOnRequest with Validates", []TestOption{WithSequencer(Validates(), ValidatesOnRequest())}, "Validates conflicts with ValidatesOnRequest"},
		{"ValidatesOnRequest with ExecutionClientOnly", []TestOption{WithFollower(ValidatesOnRequest(), ExecutionClientOnly())}, "ValidatesOnRequest conflicts with ExecutionClientOnly"},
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

func TestWithSequencerAccumulates(t *testing.T) {
	b := newBuilder()
	WithSequencer()(b)
	WithSequencer(Validates())(b)
	b.validate()
	if !b.sequencer.validates {
		t.Fatal("a later WithSequencer call dropped Validates")
	}
	if got := b.topology(); got != TopologyL1L2 {
		t.Fatalf("topology = %v, want TopologyL1L2, because Validates adds the parent chain", got)
	}
}

func TestValidatingFollowerAddsTheParentChain(t *testing.T) {
	b := newBuilder()
	WithFollower(Validates())(b)
	b.validate()
	if got := b.topology(); got != TopologyMultiNode {
		t.Fatalf("topology = %v, want TopologyMultiNode", got)
	}
}

func TestValidatesOnRequestRunsNoBlockValidatorAndNoCheck(t *testing.T) {
	b := newBuilder()
	b.name = "X"
	WithSequencer(ValidatesOnRequest())(b)
	b.validate()
	if got := b.topology(); got != TopologyL1L2 {
		t.Fatalf("topology = %v, want TopologyL1L2, because ValidatesOnRequest adds the parent chain", got)
	}
	if w := b.weight(); w != 2 {
		t.Fatalf("weight = %d, want 2, because no block validator runs", w)
	}
	cell := expandMatrix(b, scheduleParams{})[0]
	if len(cell.Checks) != 0 {
		t.Fatalf("checks = %d, want none", len(cell.Checks))
	}
	if cell.Spec.validator.IsNone() {
		t.Fatal("no validator kind for the node's valnode")
	}
}

func TestWithAddressFilterMayRepeat(t *testing.T) {
	b := newBuilder()
	WithAddressFilter()(b)
	WithAddressFilter()(b)
	if !b.sequencer.addressFilter {
		t.Fatal("WithAddressFilter left the sequencer without a filter")
	}
}

func TestFollowerWithoutAParentChain(t *testing.T) {
	b := newBuilder()
	WithFollower()(b)
	b.validate()
	if got := b.topology(); got != TopologyMultiNode {
		t.Fatalf("topology = %v, want TopologyMultiNode", got)
	}
	if b.freeze("").parentChain {
		t.Fatal("a follower added a parent chain")
	}
}

func TestOldNodeOptionsMatchTheirReplacements(t *testing.T) {
	cases := []struct {
		name     string
		old, new []TestOption
	}{
		{"WithMultiNode", []TestOption{WithMultiNode()}, []TestOption{WithL1(), WithFollower()}},
		{"FollowerValidates", []TestOption{WithMultiNode(FollowerValidates())}, []TestOption{WithL1(), WithFollower(Validates())}},
		{"FollowerSequences", []TestOption{WithMultiNode(FollowerSequences())}, []TestOption{WithL1(), WithFollower(Sequences())}},
		{"FollowerExecutionClientOnly", []TestOption{WithMultiNode(FollowerExecutionClientOnly())}, []TestOption{WithL1(), WithFollower(ExecutionClientOnly())}},
		{"WithValidation", []TestOption{WithValidation()}, []TestOption{WithSequencer(Validates())}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			old, repl := newBuilder(), newBuilder()
			Compose(c.old...)(old)
			Compose(c.new...)(repl)
			if !reflect.DeepEqual(old.freeze(""), repl.freeze("")) || !reflect.DeepEqual(old.followers, repl.followers) {
				t.Fatalf("%s builds %+v with followers %+v, want %+v with %+v", c.name, old.freeze(""), old.followers, repl.freeze(""), repl.followers)
			}
		})
	}
}

func TestParentChainFaultsAddsTheParentChain(t *testing.T) {
	cases := []struct {
		opt  TestOption
		want Topology
	}{
		{WithSequencer(ParentChainFaults()), TopologyL1L2},
		{WithFollower(ParentChainFaults()), TopologyMultiNode},
	}
	for _, c := range cases {
		b := newBuilder()
		c.opt(b)
		b.validate()
		if got := b.topology(); got != c.want {
			t.Fatalf("topology = %v, want %v", got, c.want)
		}
	}
}
