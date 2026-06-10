// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package api

import (
	"context"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"

	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

// queueConsumer drains filterQueue / unfilterQueue via a single goroutine to avoid nonce collisions.
type queueConsumer struct {
	stopwaiter.StopWaiter

	filterQueue   <-chan common.Hash
	unfilterQueue <-chan common.Hash
	txOpts        *bind.TransactOpts
	manager       *atomic.Pointer[precompilesgen.ArbFilteredTransactionsManager]
}

func newQueueConsumer(
	filterQueue <-chan common.Hash,
	unfilterQueue <-chan common.Hash,
	txOpts *bind.TransactOpts,
	manager *atomic.Pointer[precompilesgen.ArbFilteredTransactionsManager],
) *queueConsumer {
	return &queueConsumer{
		filterQueue:   filterQueue,
		unfilterQueue: unfilterQueue,
		txOpts:        txOpts,
		manager:       manager,
	}
}

func (c *queueConsumer) Start(ctx context.Context) {
	c.StopWaiter.Start(ctx, c)
	c.LaunchThread(func(ctx context.Context) {
		for {
			select {
			case <-ctx.Done():
				return
			case h := <-c.filterQueue:
				filterQueueDepthGauge.Update(int64(len(c.filterQueue)))
				c.filter(ctx, h)
			case h := <-c.unfilterQueue:
				c.unfilter(ctx, h)
			}
		}
	})
}

func (c *queueConsumer) filter(ctx context.Context, h common.Hash) {
	c.submit(ctx, "filter", h, func(m *precompilesgen.ArbFilteredTransactionsManager, o *bind.TransactOpts) (*types.Transaction, error) {
		return m.AddFilteredTransaction(o, h)
	}, addFilteredTransactionSuccessCounter, addFilteredTransactionFailureCounter)
}

func (c *queueConsumer) unfilter(ctx context.Context, h common.Hash) {
	c.submit(ctx, "unfilter", h, func(m *precompilesgen.ArbFilteredTransactionsManager, o *bind.TransactOpts) (*types.Transaction, error) {
		return m.DeleteFilteredTransaction(o, h)
	}, nil, nil)
}

func (c *queueConsumer) submit(
	ctx context.Context,
	op string,
	h common.Hash,
	call func(*precompilesgen.ArbFilteredTransactionsManager, *bind.TransactOpts) (*types.Transaction, error),
	successes, failures *metrics.Counter,
) {
	if ctx.Err() != nil {
		return
	}
	txOpts := *c.txOpts
	txOpts.Context = ctx

	log.Info("Received "+op+" request", "txHash", h.Hex())
	manager := c.manager.Load()
	if manager == nil {
		log.Warn("Sequencer client not set yet")
		return
	}
	tx, err := call(manager, &txOpts)
	if err != nil {
		if failures != nil {
			failures.Inc(1)
		}
		log.Warn("Failed to "+op+" transaction", "txHash", h.Hex(), "err", err)
		return
	}
	if successes != nil {
		successes.Inc(1)
	}
	log.Info("Submitted "+op+" transaction", "txHash", h.Hex(), "onchainTxHash", tx.Hash().Hex())
}
