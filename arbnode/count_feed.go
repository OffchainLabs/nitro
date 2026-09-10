// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbnode

import "sync"

// countFeed broadcasts "this count changed, read it again". Signals are
// buffered and channels stay open on unsubscribe: a count has no next write to
// carry a missed signal, and a closed channel would spin a waiting select.
type countFeed struct {
	mutex sync.Mutex
	subs  map[chan struct{}]struct{}
}

// subscribe returns a signal channel and a function that stops delivery.
// Changes before it returns are not delivered, so subscribe before reading.
func (f *countFeed) subscribe() (<-chan struct{}, func()) {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	if f.subs == nil {
		f.subs = make(map[chan struct{}]struct{})
	}
	ch := make(chan struct{}, 1)
	f.subs[ch] = struct{}{}
	return ch, func() { f.unsubscribe(ch) }
}

func (f *countFeed) unsubscribe(ch chan struct{}) {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	delete(f.subs, ch)
}

// notify signals every subscriber without blocking, so no subscriber can
// stall the caller or another subscriber.
func (f *countFeed) notify() {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	for ch := range f.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
