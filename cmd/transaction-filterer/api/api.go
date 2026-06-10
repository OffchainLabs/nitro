// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package api

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
)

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
)

const filterQueueSize = 100

type TransactionFiltererAPI struct {
	filterQueue   chan<- common.Hash
	unfilterQueue chan<- common.Hash
}

// Filter enqueues txHashToFilter for addition to the on-chain filter set.
func (t *TransactionFiltererAPI) Filter(ctx context.Context, txHashToFilter common.Hash) error {
	err := enqueue(ctx, t.filterQueue, txHashToFilter)
	if err == nil {
		filterQueueDepthGauge.Update(int64(len(t.filterQueue)))
	}
	return err
}

// Unfilter enqueues txHashToUnfilter for removal from the on-chain filter set.
func (t *TransactionFiltererAPI) Unfilter(ctx context.Context, txHashToUnfilter common.Hash) error {
	return enqueue(ctx, t.unfilterQueue, txHashToUnfilter)
}

func enqueue(ctx context.Context, q chan<- common.Hash, h common.Hash) error {
	select {
	case q <- h:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type Service struct {
	api      *TransactionFiltererAPI
	consumer *queueConsumer
	pruner   *pruner
	manager  *atomic.Pointer[precompilesgen.ArbFilteredTransactionsManager]
}

func NewService(
	manager *precompilesgen.ArbFilteredTransactionsManager,
	txOpts *bind.TransactOpts,
	pruneOpts *PruneOptions,
) *Service {
	managerPtr := &atomic.Pointer[precompilesgen.ArbFilteredTransactionsManager]{}
	if manager != nil {
		managerPtr.Store(manager)
	}
	filterQueue := make(chan common.Hash, filterQueueSize)
	unfilterQueue := make(chan common.Hash, filterQueueSize)
	return &Service{
		api: &TransactionFiltererAPI{
			filterQueue:   filterQueue,
			unfilterQueue: unfilterQueue,
		},
		consumer: newQueueConsumer(filterQueue, unfilterQueue, txOpts, managerPtr),
		pruner:   newPruner(pruneOpts, managerPtr, unfilterQueue),
		manager:  managerPtr,
	}
}

func (s *Service) Start(ctx context.Context) {
	s.consumer.Start(ctx)
	s.pruner.Start(ctx)
}

func (s *Service) StopAndWait() {
	s.pruner.StopAndWait()
	s.consumer.StopAndWait()
}

// Only used for testing.
// Sequencer and Service depend on each other, as a workaround for the egg/chicken problem,
// we set the sequencer client after both are created.
func (s *Service) SetSequencerClient(_ *testing.T, sequencerClient *ethclient.Client) error {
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

var DefaultStackConfig = node.Config{
	DataDir:             "", // ephemeral
	HTTPPort:            node.DefaultHTTPPort,
	AuthAddr:            node.DefaultAuthHost,
	AuthPort:            node.DefaultAuthPort,
	AuthVirtualHosts:    node.DefaultAuthVhosts,
	HTTPModules:         []string{gethexec.TransactionFiltererNamespace},
	HTTPHost:            node.DefaultHTTPHost,
	HTTPVirtualHosts:    []string{"localhost"},
	HTTPTimeouts:        rpc.DefaultHTTPTimeouts,
	WSHost:              node.DefaultWSHost,
	WSPort:              node.DefaultWSPort,
	WSModules:           []string{gethexec.TransactionFiltererNamespace},
	GraphQLVirtualHosts: []string{"localhost"},
	P2P: p2p.Config{
		ListenAddr:  "",
		NoDiscovery: true,
		NoDial:      true,
	},
}

func NewStack(
	stackConfig *node.Config,
	txOpts *bind.TransactOpts,
	sequencerClient *ethclient.Client,
	pruneOpts *PruneOptions,
) (*node.Node, *Service, error) {
	stack, err := node.New(stackConfig)
	if err != nil {
		return nil, nil, err
	}

	var arbFilteredTransactionsManager *precompilesgen.ArbFilteredTransactionsManager
	if sequencerClient != nil {
		arbFilteredTransactionsManager, err = precompilesgen.NewArbFilteredTransactionsManager(
			types.ArbFilteredTransactionsManagerAddress,
			sequencerClient,
		)
		if err != nil {
			return nil, nil, err
		}
	}

	service := NewService(arbFilteredTransactionsManager, txOpts, pruneOpts)
	apis := []rpc.API{{
		Namespace: gethexec.TransactionFiltererNamespace,
		Version:   "1.0",
		Service:   service.api,
		Public:    true,
	}}
	stack.RegisterAPIs(apis)

	stack.RegisterHandler("liveness", "/liveness", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	stack.RegisterHandler("readiness", "/readiness", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	return stack, service, nil
}
