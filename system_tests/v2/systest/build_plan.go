// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	arbtest "github.com/offchainlabs/nitro/system_tests"
)

// buildStep starts one part of a run, such as a node, after the steps named in after.
type buildStep struct {
	name  string
	after []string
	run   func(*buildRun)
}

// buildRun holds the state a run's steps share during the build.
type buildRun struct {
	t   *testing.T
	ctx context.Context
	e   *Env
	// o gains the pre-builds' config mutators once they start.
	o           overrides
	chainConfig *params.ChainConfig
	// l1 is nil without a parent chain.
	l1       *l1Chain
	initMsg  *arbostypes.ParsedInitMessage
	wasmRoot common.Hash
	l2Info   *arbtest.BlockchainTestInfo
	stops    []func()
}

// onStop adds fn to what the run stops at teardown, or in the rollback if the build fails.
func (r *buildRun) onStop(fn func()) { r.stops = append(r.stops, fn) }

func (r *buildRun) stop() {
	for _, fn := range slices.Backward(r.stops) {
		fn()
	}
}

// planFor lists the steps that build a run of spec, in the order they run when no
// edge says otherwise.
func planFor(spec Spec, o overrides) []buildStep {
	var plan []buildStep
	add := func(name string, run func(*buildRun), after ...string) {
		if after == nil && len(plan) > 0 {
			after = []string{plan[len(plan)-1].name}
		}
		plan = append(plan, buildStep{name: name, after: after, run: run})
	}
	if spec.parentChain {
		add("l1", startL1)
		add("rollup", deployL2Rollup)
	}
	add("prebuilds", prepareL2)
	if o.coordinator != nil {
		add("coordinator", func(r *buildRun) { r.o.coordinator.writePriorities(r.e, coordinatorMembers(r.o)) })
	}
	add("l2", buildSequencer)
	for _, fp := range followersFor(o) {
		fp.external = spec.FollowerExec != ""
		add(fp.name, func(r *buildRun) { buildFollower(r, fp) })
	}
	if spec.L3 {
		add("l3", buildL3, "l2")
		for i, fs := range o.L3Followers {
			fp := followerParams{name: followerName("l3-follower", i), spec: fs}
			add(fp.name, func(r *buildRun) { buildL3Follower(r, fp) })
		}
	}
	return plan
}

// runPlan runs plan's steps and returns a cleanup that stops what they started,
// last started first. A step that fails stops everything started so far instead.
func runPlan(r *buildRun, plan []buildStep) func() {
	r.t.Helper()
	order, err := planOrder(plan)
	if err != nil {
		r.t.Fatal(err)
	}
	rb := rollbackGuard{e: r.e}
	rb.stage(r.stop)
	defer rb.run()
	for _, s := range order {
		s.run(r)
	}
	rb.commit()
	return r.stop
}

// planOrder puts each step after the steps it names. Where no edge decides, plan
// order does, so a plan listed in dependency order runs as listed.
func planOrder(plan []buildStep) ([]buildStep, error) {
	index := make(map[string]int, len(plan))
	for i, s := range plan {
		if _, dup := index[s.name]; dup {
			return nil, fmt.Errorf("systest: two build steps are named %q", s.name)
		}
		index[s.name] = i
	}
	for _, s := range plan {
		for _, a := range s.after {
			if _, ok := index[a]; !ok {
				return nil, fmt.Errorf("systest: build step %q runs after %q, which the plan doesn't have", s.name, a)
			}
		}
	}
	done := make([]bool, len(plan))
	order := make([]buildStep, 0, len(plan))
	for len(order) < len(plan) {
		next := slices.IndexFunc(plan, func(s buildStep) bool {
			return !done[index[s.name]] && !slices.ContainsFunc(s.after, func(a string) bool { return !done[index[a]] })
		})
		if next < 0 {
			var stuck []string
			for i, s := range plan {
				if !done[i] {
					stuck = append(stuck, s.name)
				}
			}
			return nil, fmt.Errorf("systest: build steps %v wait on each other", stuck)
		}
		done[next] = true
		order = append(order, plan[next])
	}
	return order, nil
}

func buildFollower(r *buildRun, fp followerParams) {
	r.t.Helper()
	var parentInfo *arbtest.BlockchainTestInfo
	var rollup *chaininfo.RollupAddresses
	if r.e.L1 != nil {
		parentInfo, rollup = r.e.L1.Info, r.e.L1.rollup
	}
	h := buildFollowerNode(r.t, r.ctx, r.e.Spec, r.o, r.e, parentInfo, r.e.L2, rollup, fp)
	r.e.L2Followers = append(r.e.L2Followers, h)
	r.onStop(h.stopNode)
}

// buildL3Follower builds an L3 follower, which no WithNodeConfig hook reaches.
func buildL3Follower(r *buildRun, fp followerParams) {
	r.t.Helper()
	h := buildFollowerNode(r.t, r.ctx, r.e.Spec, overrides{}, r.e, r.e.L2.Info, r.e.L3, r.e.L3.boot.addresses, fp)
	r.e.L3Followers = append(r.e.L3Followers, h)
	r.onStop(h.stopNode)
}
