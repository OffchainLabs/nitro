// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"flag"
	"fmt"
	"strconv"
	"sync"
	"testing"

	"golang.org/x/sync/semaphore"
)

// runPool runs items on worker goroutines that share a weighted semaphore of
// size capacity. Each item is a direct subtest of t, so its name never depends
// on which worker ran it. run is injected so pool_test.go can stub it.
func runPool(t *testing.T, capacity int, items []scheduledTest, run func(*testing.T, scheduledTest)) {
	t.Helper()
	if len(items) == 0 {
		return
	}
	if len(items) == 1 {
		t.Run(items[0].Spec.Name, func(t *testing.T) { run(t, items[0]) })
		return
	}

	workers, err := planPool(capacity, testParallel(), items)
	if err != nil {
		t.Fatal(err)
	}

	sema := semaphore.NewWeighted(int64(capacity))
	drain := func(queues ...<-chan scheduledTest) {
		for _, queue := range queues {
			for item := range queue {
				runPoolItem(t, t.Context(), sema, capacity, item, run)
			}
		}
	}
	shared, reth := splitRethLane(items)
	sharedQueue := queueOf(shared)
	var wg sync.WaitGroup
	if len(reth) > 0 {
		wg.Go(func() { drain(queueOf(reth), sharedQueue) })
		workers--
	}
	for range workers {
		wg.Go(func() { drain(sharedQueue) })
	}
	// Go's testing package requires every t.Run on t to return before t's test function does.
	wg.Wait()
}

func queueOf(items []scheduledTest) <-chan scheduledTest {
	queue := make(chan scheduledTest, len(items))
	for _, it := range items {
		queue <- it
	}
	close(queue)
	return queue
}

// splitRethLane separates the runnable reth items that aren't exclusive, which one worker runs.
// They take turns on one arb-reth process, and a worker that waits for it runs nothing else.
func splitRethLane(items []scheduledTest) (shared, reth []scheduledTest) {
	for _, it := range items {
		if it.Spec.FollowerExec != "" && it.SkipReason == "" && !it.Spec.Exclusive {
			reth = append(reth, it)
		} else {
			shared = append(shared, it)
		}
	}
	return shared, reth
}

func testParallel() int {
	n, err := strconv.Atoi(flag.Lookup("test.parallel").Value.String())
	if err != nil {
		panic(fmt.Sprintf("systest: reading -test.parallel: %v", err))
	}
	return n
}

// planPool returns the worker count for items at the given capacity, or an
// error when capacity can't fit the heaviest item — which would otherwise
// deadlock the weighted semaphore. The count is also capped at parallel, the
// -test.parallel value, so a -systest.max-weight above it doesn't raise how
// many scenarios run at once.
func planPool(capacity, parallel int, items []scheduledTest) (workers int, err error) {
	heaviest := maxWeight(items)
	if capacity < int(heaviest) {
		return 0, fmt.Errorf("scheduler capacity (%d) < max scheduled weight (%d) — raise the scheduler capacity or filter out heavier tests", capacity, heaviest)
	}
	return min(capacity, len(items), parallel), nil
}

// runPoolItem acquires the weighted slot, runs the item in a subtest, and
// always releases — even on panic. Skipped items run without acquiring.
func runPoolItem(t *testing.T, ctx context.Context, sema *semaphore.Weighted, capacity int, item scheduledTest, run func(*testing.T, scheduledTest)) {
	if item.SkipReason != "" {
		t.Run(item.Spec.Name, func(t *testing.T) {
			run(t, item)
		})
		return
	}
	w := slots(item, capacity)
	if !acquireOrReport(t, ctx, sema, item, w) {
		return
	}
	defer sema.Release(w)
	t.Run(item.Spec.Name, func(t *testing.T) {
		run(t, item)
	})
}

// slots is the semaphore weight an item holds. An exclusive item takes the whole
// capacity, which the in-order semaphore grants only when nothing else is running.
func slots(item scheduledTest, capacity int) int64 {
	if item.Spec.Exclusive {
		return int64(capacity)
	}
	return int64(item.Spec.Weight)
}

// acquireOrReport acquires n slots for the item. A failed Acquire (ctx
// cancelled mid-drain) is reported as an error and returns false instead of
// silently dropping the item, so a partial run can't be reported as PASS.
func acquireOrReport(t testing.TB, ctx context.Context, sema *semaphore.Weighted, item scheduledTest, n int64) bool {
	if err := sema.Acquire(ctx, n); err != nil {
		t.Errorf("scheduled test %q dropped before running: %v", item.Spec.Name, err)
		return false
	}
	return true
}
