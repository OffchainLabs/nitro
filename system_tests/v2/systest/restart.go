// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"errors"
	"fmt"
	"slices"

	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/util/testhelpers/env"
)

// RestartOption changes a node's config before Restart starts it again. The
// change carries over to later restarts.
type RestartOption func(*nodeBoot)

// RestartWithNodeConfig changes the restarted node's consensus config.
func RestartWithNodeConfig(f func(*arbnode.Config)) RestartOption {
	return func(b *nodeBoot) { f(b.nodeCfg) }
}

// RestartWithExecConfig changes the restarted node's execution config.
func RestartWithExecConfig(f func(*gethexec.Config)) RestartOption {
	return func(b *nodeBoot) { f(b.execCfg) }
}

// RestartWithStackConfig changes the restarted node's geth stack config.
func RestartWithStackConfig(f func(*node.Config)) RestartOption {
	return func(b *nodeBoot) { f(b.stackCfg) }
}

// Restart stops the node if it is running and starts it again on the same data
// directory, replacing h's clients and nodes in place. Call it from the scenario
// goroutine only. A contract bound to the old Client stops working.
//
// The node needs an on-disk database, which WithRestartableNode provides.
// Before the scenario returns, restart any node it stopped, or the validation,
// staking, and follower-sync checks that run afterward fail.
func (h *L2Handle) Restart(opts ...RestartOption) {
	h.e.t.Helper()
	h.e.Require(h.restartable())
	h.Stop()
	for _, o := range opts {
		o(h.boot)
	}
	h.e.Require(h.restartable())
	bootNode(h)
}

// Start boots a StartsLater follower. Call it once, from the scenario goroutine only.
func (h *L2Handle) Start() {
	h.e.t.Helper()
	h.e.True(h.notStarted(), "systest: %s isn't waiting to start; Start boots a StartsLater follower once", h.name)
	bootNode(h)
	h.stopMu.Lock()
	defer h.stopMu.Unlock()
	h.unstarted = false
}

func (h *L2Handle) notStarted() bool {
	h.stopMu.Lock()
	defer h.stopMu.Unlock()
	return h.unstarted
}

func (h *L2Handle) restartable() error {
	if h.notStarted() {
		return fmt.Errorf("systest: Restart does not start %s, which starts later; call Start", h.name)
	}
	if h.boot == nil {
		return fmt.Errorf("systest: Restart does not support %s, which runs on an external execution client", h.name)
	}
	if h.parentOfL3 {
		return errors.New("systest: Restart does not support the L2 under WithL3, because the restarted L2 serves HTTP on a new port and the L3 nodes keep the old one")
	}
	if h.e.Spec.FollowerExec != "" {
		return errors.New("systest: Restart does not support a scenario with an external follower, whose feed URL would go stale; register the scenario with WithRestartableNode()")
	}
	if h.name == "l2" && !h.e.Spec.parentChain && len(h.e.L2Followers) > 0 {
		return errors.New("systest: Restart does not support a sequencer whose followers read its feed, because their feed URL would go stale")
	}
	if h.boot.stackCfg.DBEngine == env.MemoryDB {
		return fmt.Errorf("systest: Restart would lose %s's in-memory databases; register the scenario with WithRestartableNode()", h.name)
	}
	return nil
}

// requireStarted fails a run whose scenario returned without starting a StartsLater follower.
func requireStarted(e *Env) error {
	for _, f := range e.L2Followers {
		if f.notStarted() {
			return fmt.Errorf("systest: the scenario never started %s; call Start before returning", f.name)
		}
	}
	return nil
}

// requireRunning fails a post-hook up front when the scenario left a node
// stopped, which the hook would otherwise report as a stall or a closed client.
func (e *Env) requireRunning() error {
	// An unstarted follower also reads as stopped, so its own error comes first.
	if err := requireStarted(e); err != nil {
		return err
	}
	for _, h := range slices.Concat([]*L2Handle{e.L2}, e.L2Followers, []*L2Handle{e.L3}, e.L3Followers) {
		if h != nil && h.stopped() {
			if h.boot != nil && h.boot.fatals.get() != nil {
				return fmt.Errorf("systest: %s stopped on the fatal it expected", h.name)
			}
			return fmt.Errorf("systest: the scenario left %s stopped; Restart it before returning", h.name)
		}
	}
	return nil
}
