// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package changefeed

import "sync"

// Feed broadcasts "this value changed, read it again", and its zero value is
// ready to use. Signals are buffered and channels stay open on unsubscribe: a
// value has no next write to carry a missed signal, and a closed channel would
// spin a waiting select.
type Feed struct {
	mutex sync.Mutex
	subs  map[chan struct{}]struct{}
}

// Subscribe returns a signal channel and a function that stops delivery.
// Changes before Subscribe returns are not delivered, so subscribe before
// reading.
func (f *Feed) Subscribe() (<-chan struct{}, func()) {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	if f.subs == nil {
		f.subs = make(map[chan struct{}]struct{})
	}
	ch := make(chan struct{}, 1)
	f.subs[ch] = struct{}{}
	return ch, func() { f.unsubscribe(ch) }
}

func (f *Feed) unsubscribe(ch chan struct{}) {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	delete(f.subs, ch)
}

// Notify signals every subscriber without blocking, so no subscriber can
// stall the caller or another subscriber.
func (f *Feed) Notify() {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	for ch := range f.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
