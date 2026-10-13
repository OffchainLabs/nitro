// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package submitter

import (
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

func startTestSubmitter(t *testing.T) *Submitter {
	t.Helper()
	s := New(&bind.TransactOpts{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.Start(ctx)
	t.Cleanup(s.StopAndWait)
	return s
}

func waitForDrain(t *testing.T, q chan common.Hash) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for len(q) > 0 {
		select {
		case <-timeout:
			t.Fatal("timed out waiting for queue to drain")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestFilterConsumesFromQueue(t *testing.T) {
	s := startTestSubmitter(t)

	const n = 5
	for i := range n {
		s.FilterQueue <- common.BytesToHash([]byte{byte(i)})
	}
	waitForDrain(t, s.FilterQueue)
}

func TestUnfilterConsumesFromQueue(t *testing.T) {
	s := startTestSubmitter(t)

	const n = 5
	for i := range n {
		s.UnfilterQueue <- common.BytesToHash([]byte{byte(i)})
	}
	waitForDrain(t, s.UnfilterQueue)
}
