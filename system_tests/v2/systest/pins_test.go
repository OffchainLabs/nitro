// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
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

// configuredWithRoles mirrors the roles configureSequencer and buildFollowerNode
// apply, without the valnode or wasm machines they need.
func configuredWithRoles(t *testing.T, spec Spec, follower *followerParams) (*NodeConfig, []pin) {
	t.Helper()
	if follower == nil {
		c := newNodeConfig(t, spec, arbnode.ConfigDefaultL1Test(), nil)
		if spec.Validate || spec.validatesOnRequest {
			if err := configureValidation(c, "ws://shared", spec.ChainTipRecorder, spec.Validate); err != nil {
				t.Fatal(err)
			}
		}
		if spec.FollowerExec != "" {
			c.Node.Feed.Output = wsbroadcastserver.DefaultTestBroadcasterConfig
			c.Node.Feed.Output.Enable = true
		}
		return c, sequencerPins(spec, nodeSpec{})
	}
	fp := *follower
	base := arbnode.ConfigDefaultL1NonSequencerTest()
	if fp.spec.sequences {
		base = arbnode.ConfigDefaultL1Test()
	}
	c := newNodeConfig(t, spec, base, nil)
	if fp.spec.addressFilter {
		newAddressFilter(t, c.Exec)
	}
	if fp.spec.sequences {
		c.Node.BatchPoster.Enable = false
	} else {
		c.Exec.Sequencer.Enable = false
	}
	if fp.spec.usesValnode() {
		if err := configureValidation(c, "ws://shared", spec.ChainTipRecorder, fp.spec.validates); err != nil {
			t.Fatal(err)
		}
	}
	if fp.spec.stakes {
		enableStaker(c, spec, fp.name, fp.stakerIndex)
	}
	return c, followerPins(spec, fp)
}

func TestHookChangingAPinFailsTheBuild(t *testing.T) {
	plain := &followerParams{name: "follower"}
	sequencing := &followerParams{name: "follower", spec: nodeSpec{sequences: true}}
	validating := &followerParams{name: "follower", spec: nodeSpec{validates: true}}
	onRequest := &followerParams{name: "follower", spec: nodeSpec{validatesOnRequest: true}}
	filtered := &followerParams{name: "follower", spec: nodeSpec{addressFilter: true}}
	staking := &followerParams{name: "follower2", spec: nodeSpec{validates: true, stakes: true}}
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, pins := configuredWithRoles(t, tc.spec, tc.follower)
			node := "l2"
			if tc.follower != nil {
				node = tc.follower.name
			}
			var shared, own []func(*NodeConfig, *Env)
			if tc.shared != nil {
				shared = append(shared, func(c *NodeConfig, _ *Env) { tc.shared(c) })
			}
			if tc.own != nil {
				own = append(own, func(c *NodeConfig, _ *Env) { tc.own(c) })
			}
			err := applyHooks(c, newEnv(t, context.Background(), tc.spec), node, pins, shared, own)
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
