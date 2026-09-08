// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/util/containers"
)

func TestFollowerExecEligibility(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(*builder)
		params     scheduleParams
		wantReason string
	}{
		{"L2-only", func(b *builder) {}, scheduleParams{}, "L2-only scenarios assume no parent chain"},
		{"with L1", func(b *builder) { WithL1()(b) }, scheduleParams{}, ""},
		{"multi-node", func(b *builder) { WithMultiNode()(b) }, scheduleParams{}, ""},
		{"full stack", func(b *builder) { WithStakingValidation()(b) }, scheduleParams{}, "full-stack follower runs a staker; external exec clients lack the recorder API"},
		{"arbos pin", func(b *builder) { WithL1()(b); WithArbOS(params.ArbosVersion_40)(b) }, scheduleParams{}, "pinned ArbOS version changes the genesis"},
		{"arbos pin param", func(b *builder) { WithL1()(b) }, scheduleParams{ArbOS: containers.Some(uint64(params.ArbosVersion_40))}, "pinned ArbOS version changes the genesis"},
		{"arbos matrix", func(b *builder) { WithL1()(b); MatrixArbOS(params.ArbosVersion_30, params.ArbosVersion_40)(b) }, scheduleParams{}, "ArbOS matrix changes the genesis"},
		{"arbos matrix param", func(b *builder) { WithL1()(b) }, scheduleParams{MatrixArbOS: []uint64{params.ArbosVersion_30, params.ArbosVersion_40}}, "ArbOS matrix changes the genesis"},
		{"arbos init", func(b *builder) { WithL1()(b); WithArbOSInit(params.ArbOSInit{})(b) }, scheduleParams{}, "custom ArbOS init changes the genesis"},
		{"init data override", func(b *builder) {
			WithL1()(b)
			WithInitDataOverride(func(*statetransfer.ArbosInitializationInfo) {})(b)
		}, scheduleParams{}, "init data override changes the genesis"},
		{"chain config override", func(b *builder) { WithL1()(b); WithChainConfigOverride(func(*params.ChainConfig) {})(b) }, scheduleParams{}, "chain config override changes the genesis"},
		{"follower exec override", func(b *builder) { WithMultiNode()(b); WithFollowerExecConfigOverride(func(*gethexec.Config) {})(b) }, scheduleParams{}, "follower exec-config overrides only apply to the in-process geth follower"},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			c.setup(b)
			ok, reason := b.followerExecEligible(c.params)
			if ok != (c.wantReason == "") || reason != c.wantReason {
				t.Fatalf("eligible = %v, reason = %q; want reason %q", ok, reason, c.wantReason)
			}
		})
	}
}

func TestApplyFollowerExec(t *testing.T) {
	t.Run("no params value is a no-op", func(t *testing.T) {
		b := newBuilder()
		applyFollowerExec(b, scheduleParams{})
		if b.followerExec != "" || len(b.postHooks) != 0 || b.topology != TopologyL2Only {
			t.Fatalf("builder mutated without params value: %+v", b)
		}
	})
	t.Run("upgrades eligible topologies", func(t *testing.T) {
		for name, setup := range map[string]func(*builder){
			"L1L2":      func(b *builder) { WithL1()(b) },
			"MultiNode": func(b *builder) { WithMultiNode()(b) },
		} {
			t.Run(name, func(t *testing.T) {
				b := newBuilder()
				setup(b)
				applyFollowerExec(b, scheduleParams{FollowerExec: "arb-reth"})
				if b.followerExec != "arb-reth" {
					t.Fatal("followerExec not set")
				}
				if b.topology != TopologyMultiNode {
					t.Fatalf("topology = %v, want TopologyMultiNode", b.topology)
				}
				if len(b.postHooks) != 1 {
					t.Fatalf("postHooks = %d, want 1 (waitFollowersSynced)", len(b.postHooks))
				}
			})
		}
	})
	t.Run("ineligible test runs unchanged", func(t *testing.T) {
		b := newBuilder()
		WithStakingValidation()(b)
		hooks := len(b.postHooks)
		applyFollowerExec(b, scheduleParams{FollowerExec: "arb-reth"})
		if b.followerExec != "" || len(b.postHooks) != hooks || b.topology != TopologyStakingValidation {
			t.Fatalf("ineligible builder mutated: %+v", b)
		}
	})
}

func TestFreezeCarriesFollowerExec(t *testing.T) {
	b := newBuilder()
	b.followerExec = "arb-reth"
	if got := b.freeze("").FollowerExec; got != "arb-reth" {
		t.Fatalf("Spec.FollowerExec = %q, want arb-reth", got)
	}
}

func TestFollowerCallAllowed(t *testing.T) {
	tests := []struct {
		name    string
		method  string
		args    []any
		wantErr string
	}{
		{"latest read", "eth_getBlockByNumber", []any{"latest", false}, ""},
		{"numbered read", "eth_getBalance", []any{"0xabc", "0x1"}, ""},
		{"send raw tx", "eth_sendRawTransaction", []any{"0xdead"}, "read-only"},
		{"safe tag", "eth_getBlockByNumber", []any{"safe", false}, "unreliable"},
		{"finalized tag", "eth_getBalance", []any{"0xabc", "finalized"}, "unreliable"},
		{"numbered log filter", "eth_getLogs", []any{map[string]any{"fromBlock": "0x0", "toBlock": "latest"}}, ""},
		{"finalized log filter", "eth_getLogs", []any{map[string]any{"fromBlock": "finalized", "toBlock": "latest"}}, "unreliable"},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			err := followerCallAllowed(c.method, c.args)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("want allowed, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("want error containing %q, got %v", c.wantErr, err)
			}
		})
	}
}
