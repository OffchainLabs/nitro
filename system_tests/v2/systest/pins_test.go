// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/staker"
	legacystaker "github.com/offchainlabs/nitro/staker/legacy"
	"github.com/offchainlabs/nitro/wsbroadcastserver"
)

const placeholderValnodeURL = "ws://shared"

func configuredWithRoles(t *testing.T, spec Spec, follower *followerParams) (*NodeConfig, []pin) {
	t.Helper()
	if follower == nil {
		c, _ := newSequencerConfig(t, spec, overrides{}, arbnode.ConfigDefaultL1Test(), nil, placeholderValnodeURL)
		return c, sequencerPins(spec, overrides{})
	}
	c, _ := newFollowerConfig(t, spec, *follower, nil, "", placeholderValnodeURL)
	return c, followerPins(spec, *follower)
}

func TestHookChangingAPinFailsTheBuild(t *testing.T) {
	plain := &followerParams{name: "follower"}
	sequencing := &followerParams{name: "follower", spec: nodeSpec{sequences: true}}
	validating := &followerParams{name: "follower", spec: nodeSpec{validates: true}}
	onRequest := &followerParams{name: "follower", spec: nodeSpec{validatesOnRequest: true}}
	filtered := &followerParams{name: "follower", spec: nodeSpec{addressFilter: true}}
	staking := &followerParams{name: "follower2", spec: nodeSpec{validates: true, stakes: true}}
	external := &followerParams{name: "follower", external: true}
	parentChainOnly := &followerParams{name: "follower", spec: nodeSpec{parentChainOnly: true}}
	externalParentChainOnly := &followerParams{name: "follower", external: true, spec: nodeSpec{parentChainOnly: true}}
	reth := Spec{FollowerExec: "arb-reth"}
	type hook = func(*NodeConfig)
	cases := []struct {
		name     string
		spec     Spec
		follower *followerParams
		shared   hook
		own      hook
		wantErr  string // empty when the hook only changes defaults
	}{
		{
			name: "plain follower sequencing", follower: plain,
			own:     func(c *NodeConfig) { c.Exec.Sequencer.Enable = true },
			wantErr: "systest: follower: its own Config hook set Exec.Sequencer.Enable to true, which a follower without Sequences() pins to false. Declare the follower with Sequences() to make it a second sequencer.",
		},
		{
			name: "shared hook replacing the sequencer config", follower: plain,
			shared:  func(c *NodeConfig) { c.Exec.Sequencer = defaultSequencerConfig },
			wantErr: "follower: a WithNodeConfig hook set Exec.Sequencer.Enable to true",
		},
		{
			name: "env.L2 not sequencing",
			own:  func(c *NodeConfig) { c.Exec.Sequencer.Enable = false }, wantErr: "env.L2, which always sequences",
		},
		{
			name: "env.L2 under an L3 without HTTP", spec: Spec{L3: true},
			own:     func(c *NodeConfig) { c.Stack.HTTPHost = "" },
			wantErr: `systest: l2: its own Config hook set Stack.HTTPHost to "", which WithL3 pins to "127.0.0.1". The L3 nodes read the L2 over HTTP.`,
		},
		{
			name: "env.L2 under an L3 without the arb module", spec: Spec{L3: true},
			own: func(c *NodeConfig) {
				c.Stack.HTTPModules = slices.DeleteFunc(c.Stack.HTTPModules, func(m string) bool { return m == "arb" })
			},
		},
		{
			name: "sequencing follower stopping", follower: sequencing,
			own: func(c *NodeConfig) { c.Exec.Sequencer.Enable = false }, wantErr: "which Sequences() pins to true",
		},
		{
			name: "sequencing follower's block speed", follower: sequencing,
			own: func(c *NodeConfig) { c.Exec.Sequencer.MaxBlockSpeed = 100 * time.Millisecond },
		},
		{
			name: "no batch poster on any node", follower: sequencing,
			shared: func(c *NodeConfig) { c.Node.BatchPoster.Enable = false },
		},
		{
			name: "follower posting batches", follower: plain,
			own: func(c *NodeConfig) { c.Node.BatchPoster.Enable = true }, wantErr: "Node.BatchPoster.Enable to true, which a follower pins to false",
		},
		{
			name: "staker strategy", follower: staking,
			own: func(c *NodeConfig) { c.Node.Staker.Strategy = "ResolveNodes" },
		},
		{
			name: "staker off", follower: staking,
			own: func(c *NodeConfig) { c.Node.Staker.Enable = false }, wantErr: "which Stakes() pins to true",
		},
		{
			name: "staker copied onto every node", follower: plain,
			shared:  func(c *NodeConfig) { c.Node.Staker = legacystaker.TestL1ValidatorConfig },
			wantErr: "which a node without Stakes() pins to false",
		},
		{
			name: "test-owned valnode", follower: validating,
			own: func(c *NodeConfig) { c.Node.BlockValidator.ValidationServerConfigs[0].URL = "ws://own" },
		},
		{
			name: "block validator config replaced", follower: validating,
			own:     func(c *NodeConfig) { c.Node.BlockValidator = staker.TestBlockValidatorConfig },
			wantErr: "Node.BlockValidator.Enable to false, which Validates() pins to true",
		},
		{
			name: "block validator on a node that doesn't validate", follower: plain,
			own: func(c *NodeConfig) { c.Node.BlockValidator.Enable = true }, wantErr: "which a node without Validates() pins to false",
		},
		{
			name: "block validator on a node that validates on request", follower: onRequest,
			own: func(c *NodeConfig) { c.Node.BlockValidator.Enable = true }, wantErr: "which ValidatesOnRequest() pins to false",
		},
		{
			name: "recorder off on a node that validates on request", follower: onRequest,
			own: func(c *NodeConfig) { c.Exec.RecordingDatabase.Mode = gethexec.BlockRecorderModeOff }, wantErr: "the test's block recorder pins to",
		},
		{
			name: "path scheme under the legacy recorder", spec: Spec{Validate: true},
			own: func(c *NodeConfig) { c.Exec.Caching.StateScheme = "path" }, wantErr: "which the legacy block recorder pins to hash",
		},
		{
			name: "path scheme under the chain-tip recorder", spec: Spec{Validate: true, ChainTipRecorder: true},
			own: func(c *NodeConfig) { c.Exec.Caching.StateScheme = "path" },
		},
		{
			name: "recorder off", spec: Spec{Validate: true, ChainTipRecorder: true},
			own:     func(c *NodeConfig) { c.Exec.RecordingDatabase.Mode = gethexec.BlockRecorderModeOff },
			wantErr: "Exec.RecordingDatabase.Mode to off, which the test's block recorder pins to chain-tip",
		},
		{
			name: "address filter off", follower: filtered,
			own: func(c *NodeConfig) { c.Exec.TransactionFiltering.Enable = false }, wantErr: "which AddressFilter() pins to true",
		},
		{
			name: "address filter files replaced", follower: filtered,
			own: func(c *NodeConfig) {
				c.Exec.TransactionFiltering.AddressFilter.Files = []addressfilter.FileConfig{{}}
			},
			wantErr: "systest: follower: its own Config hook changed Exec.TransactionFiltering.AddressFilter.Files, which AddressFilter() pins.",
		},
		{
			name: "feed off under follower-exec", spec: Spec{FollowerExec: "arb-reth"},
			shared:  func(c *NodeConfig) { c.Node.Feed.Output.Enable = false },
			wantErr: "Node.Feed.Output.Enable to false, which -systest.follower-exec pins to true",
		},
		{
			name: "feed settings under follower-exec", spec: Spec{FollowerExec: "arb-reth"},
			shared: func(c *NodeConfig) {
				c.Node.Feed.Output = wsbroadcastserver.DefaultTestBroadcasterConfig
				c.Node.Feed.Output.Enable = true
			},
		},
		{
			name: "external follower's own hook changing Exec", spec: reth, follower: external,
			own:     func(c *NodeConfig) { c.Exec.RPC.RPCGasCap = 1 },
			wantErr: "systest: follower: its own Config hook changed Exec, which -systest.follower-exec pins. arb-reth reads no Exec setting. Register the test with WithoutExternalFollower()",
		},
		{
			name: "external follower's own hook setting a forwarding target", spec: reth, follower: external,
			own:     func(c *NodeConfig) { c.Exec.ForwardingTarget = "http://sequencer" },
			wantErr: "its own Config hook changed Exec, which -systest.follower-exec pins.",
		},
		{
			name: "external follower's own hook changing the feed", spec: reth, follower: external,
			own: func(c *NodeConfig) { c.Node.Feed.Input.URL = []string{"ws://relay"} },
		},
		{
			name: "external follower's own hook clearing the feed", spec: reth, follower: external,
			own:     func(c *NodeConfig) { c.Node.Feed.Input.URL = nil },
			wantErr: "systest: follower: a hook cleared Node.Feed.Input.URL",
		},
		{
			name: "parent-chain-only follower's own hook setting a feed", follower: parentChainOnly,
			own:     func(c *NodeConfig) { c.Node.Feed.Input.URL = []string{"ws://relay"} },
			wantErr: "which ParentChainOnly() pins",
		},
		{
			name: "shared hook setting an external parent-chain-only follower's feed", spec: reth, follower: externalParentChainOnly,
			shared:  func(c *NodeConfig) { c.Node.Feed.Input.URL = []string{"ws://relay"} },
			wantErr: "a WithNodeConfig hook changed Node.Feed.Input.URL, which ParentChainOnly() pins",
		},
		{
			name: "shared hook changing an external follower's Exec", spec: reth, follower: external,
			shared: func(c *NodeConfig) { c.Exec.RPC.RPCGasCap = 1 },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var shared, own []func(*NodeConfig, *Env)
			if tc.shared != nil {
				shared = append(shared, func(c *NodeConfig, _ *Env) { tc.shared(c) })
			}
			if tc.own != nil {
				own = append(own, func(c *NodeConfig, _ *Env) { tc.own(c) })
			}
			env := newEnv(t, context.Background(), tc.spec)
			var err error
			if tc.follower != nil && tc.follower.external {
				fp := *tc.follower
				fp.spec.config = own
				c, _ := newFollowerConfig(t, tc.spec, fp, nil, "", "")
				if !fp.spec.parentChainOnly {
					c.Node.Feed.Input.URL = []string{"ws://sequencer"}
				}
				err = applyExternalFollowerHooks(c, env, tc.spec, overrides{NodeConfig: shared}, fp)
			} else {
				c, pins := configuredWithRoles(t, tc.spec, tc.follower)
				node := "l2"
				if tc.follower != nil {
					node = tc.follower.name
				}
				err = applyHooks(c, env, node, pins, shared, own)
			}
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("want no error, got %v", err)
			case tc.wantErr != "" && err == nil:
				t.Fatalf("want an error containing %q, got nil", tc.wantErr)
			case tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr):
				t.Fatalf("error %q doesn't contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestApplyHooksNamesTheNodeWhoseHookPanics(t *testing.T) {
	e := newEnv(t, context.Background(), Spec{})
	e.L2Followers = []*L2Handle{{}}
	readsALaterFollower := []func(*NodeConfig, *Env){func(_ *NodeConfig, e *Env) { _ = e.Followers()[1] }}
	for _, tc := range []struct {
		shared, own []func(*NodeConfig, *Env)
		want        string
	}{
		{readsALaterFollower, nil, "follower2: a WithNodeConfig hook panicked"},
		{nil, readsALaterFollower, "follower2: its own Config hook panicked"},
	} {
		c := newNodeConfig(t, Spec{}, arbnode.ConfigDefaultL1NonSequencerTest(), nil)
		err := applyHooks(c, e, "follower2", nil, tc.shared, tc.own)
		for _, want := range []string{tc.want, "index out of range", hookScope, "pins_test.go"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("applyHooks = %v, want an error containing %q", err, want)
			}
		}
	}
}

func TestApplyHooksLetsAHookAssertionEndTheBuild(t *testing.T) {
	c := newNodeConfig(t, Spec{}, arbnode.ConfigDefaultL1NonSequencerTest(), nil)
	errs := recordFailures(func(e *Env) {
		err := applyHooks(c, e, "l2", nil, nil, []func(*NodeConfig, *Env){func(_ *NodeConfig, e *Env) { e.Fail("the hook's assertion") }})
		e.Fail(fmt.Sprintf("applyHooks returned %v", err))
	})
	if len(errs) != 1 || !strings.Contains(errs[0], "the hook's assertion") {
		t.Fatalf("failures = %q, want only the hook's assertion", errs)
	}
}

func TestParentChainOnlyFollowerLeavesTheSequencerFeedUnpinned(t *testing.T) {
	spec := Spec{FollowerExec: "arb-reth", parentChain: true}
	o := overrides{Followers: []nodeSpec{{parentChainOnly: true}}}
	c, _ := newSequencerConfig(t, spec, o, arbnode.ConfigDefaultL1Test(), nil, placeholderValnodeURL)
	if c.Node.Feed.Output.Enable {
		t.Fatal("the sequencer serves a feed that its parent-chain-only follower doesn't read")
	}
	for _, p := range sequencerPins(spec, o) {
		if p.field == "Node.Feed.Output.Enable" {
			t.Fatal("Node.Feed.Output.Enable is pinned, though the follower doesn't read the feed")
		}
	}
}
