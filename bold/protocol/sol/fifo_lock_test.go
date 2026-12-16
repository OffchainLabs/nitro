// Copyright 2023-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sol

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFIFOSequentialLocking(t *testing.T) {
	f := NewFIFO(10)
	var output []int
	var outputMutex sync.Mutex
	var wg sync.WaitGroup
	wg.Add(10)
	require.True(t, f.Lock())
	holdsLock := true
	// Frees the parked workers if require.Eventually fails the test before the unlock below.
	defer func() {
		if holdsLock {
			f.Unlock()
		}
	}()
	for i := 0; i < 10; i++ {
		a := i
		go func() {
			defer wg.Done()
			success := f.Lock()
			require.True(t, success, "Lock acquisition should succeed")
			outputMutex.Lock()
			output = append(output, a)
			outputMutex.Unlock()
			f.Unlock()
		}()
		// The FIFO orders waiters by when they enqueue, not when they call Lock.
		require.Eventually(t, func() bool { return len(f.waitQueue) == i+1 }, 10*time.Second, time.Millisecond)
	}
	holdsLock = false
	f.Unlock()
	wg.Wait()
	require.Equal(t, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, output)
}

func TestFIFOUnlockPanic(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("Unlock did not panic")
		}
	}()

	fifo := NewFIFO(1)

	// Try to unlock when the FIFO is already unlocked
	fifo.Unlock()
}

func TestFIFOOnlyOneLockAllowed(t *testing.T) {
	fifo := NewFIFO(1)

	// Acquire the lock
	fifo.Lock()

	// Try to acquire the lock from another goroutine
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		fifo.Lock()
		defer fifo.Unlock()
	}()

	// Wait for some time to ensure that the second goroutine doesn't acquire the lock
	select {
	case <-doneCh:
		t.Error("Second lock acquisition didn't fail within the expected time")
	case <-time.After(time.Millisecond * 100):
		t.Log("As expected, was not able to acquire the second lock")
	}

	// Release the lock
	fifo.Unlock()
}
