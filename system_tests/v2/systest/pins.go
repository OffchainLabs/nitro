// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"fmt"
	"reflect"
	"runtime/debug"
	"slices"
)

// pin is a config field a node's roles decide. The field's value after the roles is
// the value every hook must leave it at.
type pin struct {
	field string // as a hook writes it
	role  string // as the test declared it, for the error
	fix   string
	get   func(*NodeConfig) any
}

func sequencerPins(spec Spec, o overrides) []pin {
	ns := o.Sequencer
	pins := []pin{{
		field: "Exec.Sequencer.Enable", role: "env.L2, which always sequences",
		fix: "Use a follower for a node that doesn't sequence.",
		get: func(c *NodeConfig) any { return c.Exec.Sequencer.Enable },
	}, stakerPin(ns.stakes)}
	pins = append(pins, validationPins(spec, spec.Validate, spec.Validate || spec.validatesOnRequest)...)
	pins = append(pins, addressFilterPins(ns)...)
	if externalFollowerReadsFeed(spec, o.Followers) {
		pins = append(pins, pin{
			field: "Node.Feed.Output.Enable", role: "-systest.follower-exec",
			fix: "The external follower checks block hashes against this feed. Register the test with WithoutExternalFollower() to skip its reth run.",
			get: func(c *NodeConfig) any { return c.Node.Feed.Output.Enable },
		})
	}
	if spec.L3 {
		pins = append(pins, pin{
			field: "Stack.HTTPHost", role: "WithL3",
			fix: "The L3 nodes read the L2 over HTTP. To change which methods they reach, edit Stack.HTTPModules instead.",
			get: func(c *NodeConfig) any { return fmt.Sprintf("%q", c.Stack.HTTPHost) },
		})
	}
	return pins
}

func addressFilterPins(ns nodeSpec) []pin {
	if !ns.addressFilter {
		return nil
	}
	return []pin{{
		field: "Exec.TransactionFiltering.Enable", role: "AddressFilter()",
		fix: "Remove AddressFilter() to run the node without the filter.",
		get: func(c *NodeConfig) any { return c.Exec.TransactionFiltering.Enable },
	}, {
		field: "Exec.TransactionFiltering.AddressFilter.Files", role: "AddressFilter()",
		fix: "Change the filtered set with SetFilteredAddresses.",
		get: func(c *NodeConfig) any { return slices.Clone(c.Exec.TransactionFiltering.AddressFilter.Files) },
	}}
}

func followerPins(spec Spec, fp followerParams) []pin {
	sequencing := pin{
		field: "Exec.Sequencer.Enable", role: "a follower without Sequences()",
		fix: "Declare the follower with Sequences() to make it a second sequencer.",
		get: func(c *NodeConfig) any { return c.Exec.Sequencer.Enable },
	}
	if fp.spec.sequences {
		sequencing.role = "Sequences()"
		sequencing.fix = "Declare the follower without Sequences() for one that doesn't sequence."
	}
	pins := []pin{sequencing, {
		field: "Node.BatchPoster.Enable", role: "a follower",
		fix: "Only env.L2 posts batches, because a follower signs with the same parent-chain key.",
		get: func(c *NodeConfig) any { return c.Node.BatchPoster.Enable },
	}, stakerPin(fp.spec.stakes)}
	pins = append(pins, addressFilterPins(fp.spec)...)
	pins = append(pins, parentChainOnlyPins(fp.spec)...)
	return append(pins, validationPins(spec, fp.spec.validates, fp.spec.usesValnode())...)
}

func parentChainOnlyPins(ns nodeSpec) []pin {
	if !ns.parentChainOnly {
		return nil
	}
	return []pin{{
		field: "Node.Feed.Input.URL", role: "ParentChainOnly()",
		fix: "Declare the follower without ParentChainOnly() to have it read a feed.",
		get: func(c *NodeConfig) any { return slices.Clone(c.Node.Feed.Input.URL) },
	}}
}

func externalFollowerPins(spec Spec, fp followerParams) []pin {
	return append(followerPins(spec, fp), pin{
		field: "Exec", role: "-systest.follower-exec",
		fix: "arb-reth reads no Exec setting. Register the test with WithoutExternalFollower() to skip its reth run, so its first follower runs only on in-process geth.",
		// `cloneConfig` isn't used because it would panic in `Validate` on an `Exec` that a hook
		// left invalid.
		get: func(c *NodeConfig) any { return gobCopy(c.Exec) },
	})
}

func stakerPin(stakes bool) pin {
	p := pin{
		field: "Node.Staker.Enable", role: "a node without Stakes()",
		fix: "Give the node Stakes() to run a staker.",
		get: func(c *NodeConfig) any { return c.Node.Staker.Enable },
	}
	if stakes {
		p.role = "Stakes()"
		p.fix = "Remove Stakes() from the node for one that doesn't stake."
	}
	return p
}

func validationPins(spec Spec, blockValidator, usesValnode bool) []pin {
	enable := pin{
		field: "Node.BlockValidator.Enable", role: "a node without Validates()",
		fix: "Give the node Validates() to run a block validator.",
		get: func(c *NodeConfig) any { return c.Node.BlockValidator.Enable },
	}
	switch {
	case blockValidator:
		enable.role = "Validates()"
		enable.fix = "Give the node ValidatesOnRequest() to keep its valnode without a block validator, or set only the BlockValidator fields the hook means to change."
	case usesValnode:
		enable.role = "ValidatesOnRequest()"
		enable.fix = "Give the node Validates() instead to run a block validator."
	default:
		return []pin{enable}
	}
	pins := []pin{enable, {
		field: "Exec.RecordingDatabase.Mode", role: "the test's block recorder",
		fix: "The harness picks the block recorder from the state scheme, chain-tip on path and legacy on hash.",
		get: func(c *NodeConfig) any { return c.Exec.RecordingDatabase.Mode },
	}}
	if !spec.ChainTipRecorder {
		pins = append(pins, pin{
			field: "Exec.Caching.StateScheme", role: "the legacy block recorder",
			fix: "Pick the state scheme with WithStateScheme() to validate on the chain-tip recorder.",
			get: func(c *NodeConfig) any { return c.Exec.Caching.StateScheme },
		})
	}
	return pins
}

// pinCheck records the values of c's pinned fields and returns a check that errors
// when one has changed since. The error says the hooks that `scope` names changed it.
func pinCheck(c *NodeConfig, node string, pins []pin) func(scope string) error {
	want := make([]any, len(pins))
	for i, p := range pins {
		want[i] = p.get(c)
	}
	return func(scope string) error {
		for i, p := range pins {
			got := p.get(c)
			if reflect.DeepEqual(got, want[i]) {
				continue
			}
			if kind := reflect.TypeOf(got).Kind(); kind == reflect.Slice || kind == reflect.Pointer {
				return fmt.Errorf("systest: %s: %s changed %s, which %s pins. %s", node, scope, p.field, p.role, p.fix)
			}
			return fmt.Errorf("systest: %s: %s set %s to %v, which %s pins to %v. %s", node, scope, p.field, got, p.role, want[i], p.fix)
		}
		return nil
	}
}

// applyHooks runs every WithNodeConfig hook, then the node's own Config hooks. It
// errors after the first of those two groups that changes a pinned field.
func applyHooks(c *NodeConfig, e *Env, node string, pins []pin, shared, own []func(*NodeConfig, *Env)) error {
	check := pinCheck(c, node, pins)
	// A hook that reads a node that isn't built yet panics with a nil dereference or an
	// index out of range. Neither references the node, so the recovered error does.
	run := func(scope string, hooks []func(*NodeConfig, *Env)) (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("systest: %s: %s panicked: %v. If the hook read a node that isn't built yet, that's the cause. %s\n%s", node, scope, p, hookScope, debug.Stack())
			}
		}()
		for _, f := range hooks {
			f(c, e)
		}
		return nil
	}
	if err := run("a WithNodeConfig hook", shared); err != nil {
		return err
	}
	if err := check("a WithNodeConfig hook"); err != nil {
		return err
	}
	if err := run("its own Config hook", own); err != nil {
		return err
	}
	return check("its own Config hook")
}
