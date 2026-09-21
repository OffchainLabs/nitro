// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"sync"

	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/eth/catalyst"
	"github.com/ethereum/go-ethereum/event"
)

// l1Miner seals dev L1 blocks on demand, in place of the loop
// catalyst.RegisterSimulatedBeaconAPIs would start. The harness owns it so that
// sealing can be held still while a scenario rewinds the chain.
//
// Holding it still is not optional. SimulatedBeacon.sealBlock and Fork both
// reach the txpool's Sync, which parks one waiter and silently strands a
// second caller.
type l1Miner struct {
	beacon *catalyst.SimulatedBeacon
	pool   *txpool.TxPool

	// mu serializes everything that drives the beacon. Held for a whole seal
	// pass, and by the L1 control helpers for a whole rewind or time jump.
	mu sync.Mutex

	txs  chan core.NewTxsEvent
	sub  event.Subscription
	stop chan struct{}
	done chan struct{}
}

func newL1Miner(beacon *catalyst.SimulatedBeacon, pool *txpool.TxPool) *l1Miner {
	m := &l1Miner{
		beacon: beacon,
		pool:   pool,
		txs:    make(chan core.NewTxsEvent),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	// Subscribed before Start so a transaction sent the moment the stack comes
	// up still wakes the miner.
	m.sub = pool.SubscribeTransactions(m.txs, true)
	return m
}

func (m *l1Miner) Start() error {
	go m.loop()
	return nil
}

// Stop joins the sealer. Waiting is safe because the stack stops lifecycles in
// reverse registration order. The beacon and the pool outlive the pass in
// flight.
func (m *l1Miner) Stop() error {
	m.sub.Unsubscribe()
	close(m.stop)
	<-m.done
	return nil
}

// loop wakes the sealer on new transactions. The one-slot signal collapses a
// burst into a single pass.
func (m *l1Miner) loop() {
	defer close(m.done)

	seal := make(chan struct{}, 1)
	var sealer sync.WaitGroup
	sealer.Add(1)
	go func() {
		defer sealer.Done()
		for range seal {
			m.sealPending()
		}
	}()
	defer func() {
		close(seal)
		sealer.Wait()
	}()

	for {
		select {
		case <-m.stop:
			return
		case <-m.txs:
			select {
			case seal <- struct{}{}:
			default:
			}
		}
	}
}

// sealPending seals blocks until the pool has nothing executable left. The
// first seal is unconditional because the pool's count is not the set the
// payload builder draws from: a blob transaction it would include reads as
// nothing to do.
func (m *l1Miner) sealPending() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.beacon.Commit()
	for {
		// Commit logs and swallows a sealing failure. An executable the miner
		// cannot build over would otherwise spin here and hang Stop. Geth's own
		// loop checks its shutdown channel in the same place.
		select {
		case <-m.stop:
			return
		default:
		}
		if err := m.pool.Sync(); err != nil {
			return
		}
		if executable, _ := m.pool.Stats(); executable == 0 {
			return
		}
		m.beacon.Commit()
	}
}
