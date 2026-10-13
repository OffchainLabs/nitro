// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package submitter

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"

	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

const queueSize = 100

var (
	addFilteredTransactionFailureCounter = metrics.NewRegisteredCounter(
		"arb/tx_filterer/add_failure_total", nil,
	)
	addFilteredTransactionSuccessCounter = metrics.NewRegisteredCounter(
		"arb/tx_filterer/add_success_total", nil,
	)
	filterQueueDepthGauge = metrics.NewRegisteredGauge(
		"arb/tx_filterer/queue_depth", nil,
	)
	deleteFilteredTransactionFailureCounter = metrics.NewRegisteredCounter(
		"arb/tx_filterer/delete_failure_total", nil,
	)
	deleteFilteredTransactionSuccessCounter = metrics.NewRegisteredCounter(
		"arb/tx_filterer/delete_success_total", nil,
	)
	unfilterQueueDepthGauge = metrics.NewRegisteredGauge(
		"arb/tx_filterer/unfilter_queue_depth", nil,
	)
)

// Submitter drains FilterQueue / UnfilterQueue via a single goroutine to avoid nonce collisions.
// FilterQueue takes priority: a halted sequencer waits on it, nothing waits on UnfilterQueue.
type Submitter struct {
	stopwaiter.StopWaiter

	FilterQueue   chan common.Hash
	UnfilterQueue chan common.Hash

	txOpts  *bind.TransactOpts
	manager atomic.Pointer[precompilesgen.ArbFilteredTransactionsManager]
}

func New(txOpts *bind.TransactOpts, manager *precompilesgen.ArbFilteredTransactionsManager) *Submitter {
	s := &Submitter{
		FilterQueue:   make(chan common.Hash, queueSize),
		UnfilterQueue: make(chan common.Hash, queueSize),
		txOpts:        txOpts,
	}
	s.manager.Store(manager)
	return s
}

func (s *Submitter) Start(ctx context.Context) {
	s.StopWaiter.Start(ctx, s)
	s.LaunchThread(func(ctx context.Context) {
		for {
			select {
			case <-ctx.Done():
				return
			case h := <-s.FilterQueue:
				s.filter(ctx, h)
			default:
				select {
				case <-ctx.Done():
					return
				case h := <-s.FilterQueue:
					s.filter(ctx, h)
				case h := <-s.UnfilterQueue:
					s.unfilter(ctx, h)
				}
			}
		}
	})
}

func (s *Submitter) filter(ctx context.Context, h common.Hash) {
	filterQueueDepthGauge.Update(int64(len(s.FilterQueue)))
	s.submit(ctx, "filter", h, func(m *precompilesgen.ArbFilteredTransactionsManager, o *bind.TransactOpts) (*types.Transaction, error) {
		return m.AddFilteredTransaction(o, h)
	}, addFilteredTransactionSuccessCounter, addFilteredTransactionFailureCounter)
}

func (s *Submitter) unfilter(ctx context.Context, h common.Hash) {
	unfilterQueueDepthGauge.Update(int64(len(s.UnfilterQueue)))
	s.submit(ctx, "unfilter", h, func(m *precompilesgen.ArbFilteredTransactionsManager, o *bind.TransactOpts) (*types.Transaction, error) {
		return m.DeleteFilteredTransaction(o, h)
	}, deleteFilteredTransactionSuccessCounter, deleteFilteredTransactionFailureCounter)
}

func (s *Submitter) submit(
	ctx context.Context,
	op string,
	h common.Hash,
	call func(*precompilesgen.ArbFilteredTransactionsManager, *bind.TransactOpts) (*types.Transaction, error),
	successes, failures *metrics.Counter,
) {
	if ctx.Err() != nil {
		return
	}
	txOpts := *s.txOpts
	txOpts.Context = ctx

	log.Info("Received "+op+" request", "txHash", h.Hex())
	manager := s.manager.Load()
	if manager == nil {
		log.Warn("Sequencer client not set yet")
		return
	}
	tx, err := call(manager, &txOpts)
	if err != nil {
		failures.Inc(1)
		log.Warn("Failed to "+op+" transaction", "txHash", h.Hex(), "err", err)
		return
	}
	successes.Inc(1)
	log.Info("Submitted "+op+" transaction", "txHash", h.Hex(), "onchainTxHash", tx.Hash().Hex())
}

// Only used for testing.
// Sequencer and Submitter depend on each other, as a workaround for the egg/chicken problem,
// we set the sequencer client after both are created.
func (s *Submitter) SetSequencerClient(_ *testing.T, sequencerClient *ethclient.Client) error {
	if sequencerClient == nil {
		return errors.New("cannot set nil sequencer client")
	}
	arbFilteredTransactionsManager, err := precompilesgen.NewArbFilteredTransactionsManager(
		types.ArbFilteredTransactionsManagerAddress,
		sequencerClient,
	)
	if err != nil {
		return err
	}
	s.manager.Store(arbFilteredTransactionsManager)
	return nil
}
