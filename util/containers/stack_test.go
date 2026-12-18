// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package containers

import "testing"

func TestStackPopReleasesReference(t *testing.T) {
	stack := NewStack[*int]()
	first, last := new(int), new(int)
	stack.Push(first)
	stack.Push(last)
	backing := *stack

	got, err := stack.Pop()
	if err != nil || got != last {
		t.Fatalf("Pop() = %v, %v, want last value and no error", got, err)
	}
	if stack.Len() != 1 || (*stack)[0] != first {
		t.Fatal("Pop changed the remaining entry")
	}
	if backing[1] != nil {
		t.Fatal("backing array still references the popped value")
	}
}
