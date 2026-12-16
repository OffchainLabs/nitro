// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package e2e

import (
	"context"
	"sync"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/bold/testing/e2e/backend"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

type simpleHeaderProvider struct {
	stopwaiter.StopWaiter
	b     backend.Backend
	chsMu sync.Mutex
	chs   []chan<- *types.Header
}

func (s *simpleHeaderProvider) Start(ctx context.Context) {
	s.StopWaiter.Start(ctx, s)
	s.LaunchThread(s.listenToHeaders)
}

func (s *simpleHeaderProvider) listenToHeaders(ctx context.Context) {
	ch := make(chan *types.Header, 100)
	sub, err := s.b.Client().SubscribeNewHead(ctx, ch)
	if err != nil {
		panic(err)
	}
	defer sub.Unsubscribe()
	for {
		select {
		case header := <-ch:
			s.broadcast(ctx, header)
		case <-sub.Err(): //nolint:errcheck
		case <-ctx.Done():
			return
		}
	}
}

// broadcast holds chsMu across the sends so an unsubscribe can't close a channel mid-send.
func (s *simpleHeaderProvider) broadcast(ctx context.Context, header *types.Header) {
	s.chsMu.Lock()
	defer s.chsMu.Unlock()
	for _, sch := range s.chs {
		select {
		case sch <- header:
		case <-ctx.Done():
			return
		}
	}
}

func (s *simpleHeaderProvider) Subscribe(requireBlockNrUpdates bool) (<-chan *types.Header, func()) {
	ch := make(chan *types.Header, 100)
	s.chsMu.Lock()
	s.chs = append(s.chs, ch)
	s.chsMu.Unlock()
	return ch, func() {
		s.removeChannel(ch)
		close(ch)
	}
}

func (s *simpleHeaderProvider) removeChannel(ch chan<- *types.Header) {
	s.chsMu.Lock()
	defer s.chsMu.Unlock()
	for i, sch := range s.chs {
		if sch == ch {
			s.chs = append(s.chs[:i], s.chs[i+1:]...)
			return
		}
	}
}
