// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"
)

func TestAcquireOrReportDropReportsError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sema := semaphore.NewWeighted(int64(weightMax))
	rt := &recordingT{}
	item := scheduledTest{Spec: Spec{Name: "X", Weight: weightLight}}
	if acquireOrReport(rt, ctx, sema, item, int64(item.Spec.Weight)) {
		t.Fatal("acquire on a cancelled context must return false")
	}
	if rt.errCount() != 1 {
		t.Fatalf("dropped item must report exactly one error, got %d", rt.errCount())
	}
}

func TestAcquireOrReportSucceeds(t *testing.T) {
	sema := semaphore.NewWeighted(int64(weightMax))
	rt := &recordingT{}
	item := scheduledTest{Spec: Spec{Name: "X", Weight: weightLight}}
	if !acquireOrReport(rt, context.Background(), sema, item, int64(item.Spec.Weight)) {
		t.Fatal("acquire with available capacity must return true")
	}
	if rt.errCount() != 0 {
		t.Fatalf("successful acquire must not report, got %d", rt.errCount())
	}
}

func poolItems(prefix string, n int, w weight) []scheduledTest {
	items := make([]scheduledTest, n)
	for i := range items {
		items[i] = scheduledTest{Spec: Spec{Name: fmt.Sprintf("%s%d", prefix, i), Weight: w}}
	}
	return items
}

func TestPlanPool(t *testing.T) {
	cases := []struct {
		name        string
		capacity    int
		parallel    int
		items       []scheduledTest
		wantWorkers int
		wantErr     bool
	}{
		{name: "more items than capacity", capacity: 4, parallel: 16, items: poolItems("T", 10, weightLight), wantWorkers: 4},
		{name: "fewer items than capacity", capacity: 8, parallel: 16, items: poolItems("T", 3, weightLight), wantWorkers: 3},
		{name: "capacity equals heaviest weight", capacity: 4, parallel: 16, items: poolItems("T", 2, weightMax), wantWorkers: 2},
		{name: "capacity below heaviest weight", capacity: 2, parallel: 16, items: poolItems("T", 2, weightMax), wantErr: true},
		{name: "-test.parallel below capacity", capacity: 8, parallel: 2, items: poolItems("T", 12, weightLight), wantWorkers: 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			workers, err := planPool(c.capacity, c.parallel, c.items)
			if c.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if workers != c.wantWorkers {
				t.Fatalf("workers = %d, want %d", workers, c.wantWorkers)
			}
		})
	}
}

// TestRunPoolRunsEachItemOnce checks the queue is drained exactly once across
// the worker pool — no dropped or double-run items.
func TestRunPoolRunsEachItemOnce(t *testing.T) {
	const n = 25
	items := poolItems("T", n, weightLight)
	var mu sync.Mutex
	counts := map[string]int{}
	// t.Run blocks until the pool's parallel workers finish, so counts is
	// complete (and race-free) once it returns.
	t.Run("pool", func(t *testing.T) {
		runPool(t, 4, items, func(t *testing.T, item scheduledTest) {
			mu.Lock()
			counts[item.Spec.Name]++
			mu.Unlock()
		})
	})
	if len(counts) != n {
		t.Fatalf("ran %d distinct items, want %d", len(counts), n)
	}
	for name, c := range counts {
		if c != 1 {
			t.Errorf("item %q ran %d times, want 1", name, c)
		}
	}
}

func TestRunPoolRunsItemsAsDirectSubtests(t *testing.T) {
	for _, n := range []int{1, 5} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			parent := t.Name()
			var mu sync.Mutex
			var names []string
			runPool(t, 2, poolItems("T", n, weightLight), func(t *testing.T, item scheduledTest) {
				mu.Lock()
				names = append(names, t.Name())
				mu.Unlock()
				if want := parent + "/" + item.Spec.Name; t.Name() != want {
					t.Errorf("item ran as %s, want %s", t.Name(), want)
				}
			})
			if len(names) != n {
				t.Fatalf("ran %d items, want %d", len(names), n)
			}
		})
	}
}

func TestPoolCapacityFloorsToMaxWeight(t *testing.T) {
	items := []scheduledTest{{Spec: Spec{Weight: weightLight}}, {Spec: Spec{Weight: weightMax}}}
	// A base below the heaviest weight (small runner) is raised so planPool can't deadlock.
	if got := poolCapacity(1, items); got != int(weightMax) {
		t.Fatalf("poolCapacity(1) = %d, want %d", got, int(weightMax))
	}
	// A base above the heaviest weight is preserved.
	if got := poolCapacity(8, items); got != 8 {
		t.Fatalf("poolCapacity(8) = %d, want 8", got)
	}
	if _, err := planPool(poolCapacity(1, items), 16, items); err != nil {
		t.Fatalf("floored capacity must not deadlock planPool: %v", err)
	}
}

func TestRunPoolRespectsWeightCapacity(t *testing.T) {
	const capacity = 4
	var items []scheduledTest
	items = append(items, poolItems("light", 6, weightLight)...)
	items = append(items, poolItems("med", 4, weightMedium)...)
	items = append(items, poolItems("max", 2, weightMax)...)

	var mu sync.Mutex
	var cur, peak int
	t.Run("pool", func(t *testing.T) {
		runPool(t, capacity, items, func(t *testing.T, item scheduledTest) {
			mu.Lock()
			cur += int(item.Spec.Weight)
			if cur > peak {
				peak = cur
			}
			mu.Unlock()
			time.Sleep(time.Millisecond) //nolint:forbidigo // hold the slot so overlaps surface
			mu.Lock()
			cur -= int(item.Spec.Weight)
			mu.Unlock()
		})
	})
	if peak > capacity {
		t.Fatalf("peak concurrent weight %d exceeded capacity %d", peak, capacity)
	}
	if peak == 0 {
		t.Fatal("no items ran")
	}
}

// TestRunPoolExclusiveRunsAlone asserts that an exclusive item never overlaps
// another. The exclusive items sit mid-queue to keep schedule's sort out of the check.
func TestRunPoolExclusiveRunsAlone(t *testing.T) {
	const capacity = 4
	var items []scheduledTest
	items = append(items, poolItems("light", 6, weightLight)...)
	for _, name := range []string{"exclusive0", "exclusive1"} {
		items = append(items, scheduledTest{Spec: Spec{Name: name, Weight: weightLight, Exclusive: true}})
	}
	items = append(items, poolItems("after", 6, weightLight)...)

	var mu sync.Mutex
	var cur int
	var exclusiveRunning string
	ran := map[string]bool{}
	t.Run("pool", func(t *testing.T) {
		runPool(t, capacity, items, func(t *testing.T, item scheduledTest) {
			mu.Lock()
			if exclusiveRunning != "" {
				t.Errorf("%s started while %s was running", item.Spec.Name, exclusiveRunning)
			}
			if item.Spec.Exclusive {
				if cur != 0 {
					t.Errorf("%s started with %d items running, want it alone", item.Spec.Name, cur)
				}
				exclusiveRunning = item.Spec.Name
			}
			cur++
			ran[item.Spec.Name] = true
			mu.Unlock()
			time.Sleep(time.Millisecond) //nolint:forbidigo // hold the slot so overlaps surface
			mu.Lock()
			if item.Spec.Exclusive {
				exclusiveRunning = ""
			}
			cur--
			mu.Unlock()
		})
	})
	if len(ran) != len(items) {
		t.Fatalf("ran %d items, want %d", len(ran), len(items))
	}
}

func TestSkippedItemsDontConsumeCapacity(t *testing.T) {
	// A skipped weight-Max item must neither raise the required capacity nor
	// acquire slots: capacity 1 fits because only runnable items count.
	items := []scheduledTest{
		{Spec: Spec{Name: "SkippedHeavy", Weight: weightMax}, SkipReason: "unsupported state scheme"},
		{Spec: Spec{Name: "Light1", Weight: weightLight}},
		{Spec: Spec{Name: "Light2", Weight: weightLight}},
	}
	if got := maxWeight(items); got != weightLight {
		t.Fatalf("maxWeight = %d, want %d (skipped items excluded)", got, weightLight)
	}
	if _, err := planPool(1, 16, items); err != nil {
		t.Fatalf("planPool(1) = %v, want nil (skipped heavy item must not require capacity)", err)
	}
	var mu sync.Mutex
	ran := map[string]bool{}
	t.Run("pool", func(t *testing.T) {
		runPool(t, 1, items, func(t *testing.T, item scheduledTest) {
			mu.Lock()
			ran[item.Spec.Name] = true
			mu.Unlock()
			if item.SkipReason != "" {
				t.Skip(item.SkipReason)
			}
		})
	})
	if len(ran) != 3 {
		t.Fatalf("ran %d items, want 3: %v", len(ran), ran)
	}
}

func TestRunPoolRunsGethBesideWaitingRethRuns(t *testing.T) {
	if testParallel() < 2 {
		t.Skip("needs -test.parallel of at least 2")
	}
	items := []scheduledTest{
		{Spec: Spec{Name: "RethA", Weight: weightLight, FollowerExec: "arb-reth"}},
		{Spec: Spec{Name: "RethB", Weight: weightLight, FollowerExec: "arb-reth"}},
		{Spec: Spec{Name: "Geth", Weight: weightLight}},
	}
	var arbReth sync.Mutex
	gethRan := make(chan struct{})
	t.Run("pool", func(t *testing.T) {
		runPool(t, 2, items, func(t *testing.T, item scheduledTest) {
			if item.Spec.FollowerExec == "" {
				close(gethRan)
				return
			}
			arbReth.Lock()
			defer arbReth.Unlock()
			select {
			case <-gethRan:
			case <-time.After(10 * time.Second): //nolint:forbidigo // bound a starved pool so the test fails instead of hanging
				t.Error("the geth item never ran while a reth item held arb-reth")
			}
		})
	})
}

func TestSplitRethLane(t *testing.T) {
	reth := scheduledTest{Spec: Spec{Name: "Reth", FollowerExec: "arb-reth"}}
	skipped := scheduledTest{Spec: Spec{Name: "Skipped", FollowerExec: "arb-reth"}, SkipReason: "x"}
	exclusive := scheduledTest{Spec: Spec{Name: "Exclusive", FollowerExec: "arb-reth", Exclusive: true}}
	geth := scheduledTest{Spec: Spec{Name: "Geth"}}
	items := []scheduledTest{reth, skipped, exclusive, geth}
	names := func(its []scheduledTest) []string {
		var out []string
		for _, it := range its {
			out = append(out, it.Spec.Name)
		}
		return out
	}
	shared, lane := splitRethLane(items)
	if !slices.Equal(names(lane), []string{"Reth"}) || !slices.Equal(names(shared), []string{"Skipped", "Exclusive", "Geth"}) {
		t.Errorf("lane %v, shared %v; want lane [Reth]", names(lane), names(shared))
	}
}

func TestRunPoolRethWorkerJoinsTheSharedQueue(t *testing.T) {
	if testParallel() < 2 {
		t.Skip("needs -test.parallel of at least 2")
	}
	items := []scheduledTest{
		{Spec: Spec{Name: "Reth", Weight: weightLight, FollowerExec: "arb-reth"}},
		{Spec: Spec{Name: "Geth1", Weight: weightLight}},
		{Spec: Spec{Name: "Geth2", Weight: weightLight}},
	}
	geth2Ran := make(chan struct{})
	t.Run("pool", func(t *testing.T) {
		runPool(t, 2, items, func(t *testing.T, item scheduledTest) {
			switch item.Spec.Name {
			case "Geth1":
				select {
				case <-geth2Ran:
				case <-time.After(10 * time.Second): //nolint:forbidigo // bound a starved pool so the test fails instead of hanging
					t.Error("Geth2 never ran beside Geth1 after the reth item finished")
				}
			case "Geth2":
				close(geth2Ran)
			}
		})
	})
}
