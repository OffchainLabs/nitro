// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func stepNames(steps []buildStep) []string {
	names := make([]string, len(steps))
	for i, s := range steps {
		names[i] = s.name
	}
	return names
}

func TestPlanOrderRunsEachStepAfterItsEdgesAndOtherwiseInListOrder(t *testing.T) {
	order, err := planOrder([]buildStep{{name: "a"}, {name: "b", after: []string{"d"}}, {name: "c"}, {name: "d", after: []string{"a"}}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := stepNames(order), []string{"a", "c", "d", "b"}; !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestPlanOrderRejectsABrokenPlan(t *testing.T) {
	for _, tc := range []struct {
		plan []buildStep
		want string
	}{
		{[]buildStep{{name: "a", after: []string{"b"}}, {name: "b", after: []string{"a"}}}, "wait on each other"},
		{[]buildStep{{name: "a", after: []string{"missing"}}}, `"missing", which the plan doesn't have`},
		{[]buildStep{{name: "a"}, {name: "a"}}, `two build steps are named "a"`},
	} {
		if _, err := planOrder(tc.plan); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("planOrder(%v) = %v, want an error containing %q", stepNames(tc.plan), err, tc.want)
		}
	}
}

func TestRunPlanStopsWhatStartedLastStartedFirst(t *testing.T) {
	var stopped []string
	step := func(name string) buildStep {
		return buildStep{name: name, run: func(r *buildRun) { r.onStop(func() { stopped = append(stopped, name) }) }}
	}
	r := &buildRun{t: t, e: newEnv(t, context.Background(), Spec{})}
	cleanup := runPlan(r, []buildStep{step("a"), step("b"), step("c")})
	if len(stopped) != 0 {
		t.Fatalf("a successful build stopped %v", stopped)
	}
	cleanup()
	if want := []string{"c", "b", "a"}; !slices.Equal(stopped, want) {
		t.Fatalf("teardown stopped %v, want %v", stopped, want)
	}
}

func TestRunPlanStopsOnlyWhatStartedWhenAStepFails(t *testing.T) {
	var ran, stopped []string
	step := func(name string, fail bool) buildStep {
		return buildStep{name: name, run: func(r *buildRun) {
			ran = append(ran, name)
			if fail {
				runtime.Goexit()
			}
			r.onStop(func() { stopped = append(stopped, name) })
		}}
	}
	r := &buildRun{t: t, e: newEnv(t, context.Background(), Spec{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runPlan(r, []buildStep{step("a", false), step("b", false), step("c", true), step("d", false)})
	}()
	<-done
	if want := []string{"a", "b", "c"}; !slices.Equal(ran, want) {
		t.Errorf("ran %v, want %v", ran, want)
	}
	if want := []string{"b", "a"}; !slices.Equal(stopped, want) {
		t.Errorf("rollback stopped %v, want %v", stopped, want)
	}
}
