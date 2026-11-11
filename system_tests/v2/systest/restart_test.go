// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"strings"
	"testing"

	"github.com/offchainlabs/nitro/arbnode"
)

func TestRestartHookChangingAPinFails(t *testing.T) {
	staking := &followerParams{name: "follower", spec: nodeSpec{validates: true, stakes: true}}
	for _, tc := range []struct {
		name    string
		change  func(*NodeConfig, *Env)
		wantErr string // empty when the change leaves every pin alone
	}{
		{
			name:    "validator turned off",
			change:  func(c *NodeConfig, _ *Env) { c.Node.BlockValidator.Enable = false },
			wantErr: "systest: follower: a Restart hook set Node.BlockValidator.Enable to false, which Validates() pins to true.",
		},
		{
			name:    "node config replaced without the staker",
			change:  func(c *NodeConfig, _ *Env) { c.Node = arbnode.ConfigDefaultL1NonSequencerTest() },
			wantErr: "systest: follower: a Restart hook set Node.Staker.Enable to false, which Stakes() pins to true.",
		},
		{
			name: "node config replaced with a revalidation range",
			change: func(c *NodeConfig, _ *Env) {
				n := cloneConfig(c.Node)
				n.BlockValidator.Dangerous.Revalidation.StartBatch = 1
				c.Node = n
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, pins := configuredWithRoles(t, Spec{}, staking)
			h := &L2Handle{ChainHandle: ChainHandle{e: newEnv(t, context.Background(), Spec{}), name: staking.name}, boot: &nodeBoot{pins: pins}}
			h.boot.setConfig(c)
			err := h.applyRestartChanges([]func(*NodeConfig, *Env){tc.change})
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("want no error, got %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("applyRestartChanges = %v, want an error containing %q", err, tc.wantErr)
			case tc.wantErr != "" && !(h.boot.nodeCfg.BlockValidator.Enable && h.boot.nodeCfg.Staker.Enable):
				t.Fatal("the node kept a config that the pin check rejected")
			case tc.wantErr == "" && h.boot.nodeCfg.BlockValidator.Dangerous.Revalidation.StartBatch != 1:
				t.Fatal("the restarted node would run without the hook's replacement config")
			}
		})
	}
}

func TestRestartChecksTheBuiltNodesPins(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opts   []TestOption
		node   func(*Env) *L2Handle
		change func(*NodeConfig, *Env)
		want   string
	}{
		{
			name:   "sequencer",
			node:   func(e *Env) *L2Handle { return e.L2 },
			change: func(c *NodeConfig, _ *Env) { c.Exec.Sequencer.Enable = false },
			want:   "systest: l2: a Restart hook set Exec.Sequencer.Enable to false",
		},
		{
			name:   "follower",
			opts:   []TestOption{WithFollower()},
			node:   func(e *Env) *L2Handle { return e.Follower() },
			change: func(c *NodeConfig, _ *Env) { c.Node.Staker.Enable = true },
			want:   "systest: follower: a Restart hook set Node.Staker.Enable to true",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &recordingT{TB: t}
			restart := func(e *Env) { tc.node(e).Restart(tc.change) }
			item := preBuildItem(restart, append(tc.opts, WithRestartableNode())...)
			runIsolated(func() {
				runOneWith(rt, item, func(ctx context.Context, env *Env, ov overrides) func() {
					return buildNode(t, ctx, env, ov)
				})
			})
			if len(rt.errors) != 1 || !strings.Contains(rt.errors[0], tc.want) {
				t.Fatalf("failures = %q, want one containing %q", rt.errors, tc.want)
			}
		})
	}
}
