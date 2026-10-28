// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"fmt"
	"slices"
	"testing"
)

// buildStep starts one part of a run, such as a node, after the steps named in after.
type buildStep struct {
	name  string
	after []string
	run   func(*buildRun)
}

// buildRun holds the state a run's steps share during the build.
type buildRun struct {
	t     *testing.T
	e     *Env
	stops []func()
}

// onStop adds fn to what the run stops at teardown, or in the rollback if the build fails.
func (r *buildRun) onStop(fn func()) { r.stops = append(r.stops, fn) }

func (r *buildRun) stop() {
	for _, fn := range slices.Backward(r.stops) {
		fn()
	}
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
