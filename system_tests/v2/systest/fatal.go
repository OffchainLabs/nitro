// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"log"
	"sync"
)

type expectedFatals struct {
	mu      sync.Mutex
	first   error
	arrived chan struct{}
}

func newExpectedFatals() *expectedFatals {
	return &expectedFatals{arrived: make(chan struct{})}
}

func (f *expectedFatals) record(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.first != nil {
		log.Printf("systest: fatal error after the expected one: %v", err)
		return
	}
	f.first = err
	close(f.arrived)
}

// get returns nil on a nil f, a node that didn't declare ExpectsFatal.
func (f *expectedFatals) get() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.first
}

// WaitForFatal returns this node's first fatal since it last started, waiting for one if none
// has arrived. It fails the scenario unless the node declared ExpectsFatal.
func (h *L2Handle) WaitForFatal() error {
	h.e.t.Helper()
	h.e.True(h.boot != nil && h.boot.fatals != nil, "%s didn't declare ExpectsFatal", h.name)
	h.e.False(h.notStarted(), "systest: %s hasn't started; call Start before WaitForFatal", h.name)
	f := h.boot.fatals
	var err error
	h.e.Require(h.e.await(waitSpec{
		node:    h.name,
		desc:    "a fatal error",
		signals: []<-chan struct{}{f.arrived},
		check: func() (bool, string, error) {
			err = f.get()
			return err != nil, "", nil
		},
		drive: h.parentDrive(),
	}))
	return err
}
