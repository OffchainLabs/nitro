// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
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

// advanceTime seals one block at least d past the head's timestamp. It returns
// the beacon's refusal to move time while transactions are pending. The caller
// retries on that.
func (m *l1Miner) advanceTime(d time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.beacon.AdjustTime(d)
}

// AdvanceTime seals one L1 block at least d past the current head's timestamp,
// rounding d down to whole seconds. The jump holds. Later blocks keep the
// offset from wall clock on an external L1, and advance a second at a time
// under WithInProcessL1.
//
// Under WithInProcessL1, AdvanceTime blocks until the L1 mempool drains
// because the beacon refuses to move time while transactions are pending.
func (h *L1Handle) AdvanceTime(d time.Duration) {
	h.e.t.Helper()
	if h.miner == nil {
		h.e.Require(h.external.AdvanceTime(h.e.Ctx, d), "%s AdvanceTime %v", h.name, d)
		return
	}
	err := h.retryUntilPoolAllows("the L1 mempool to drain so the clock can move", func() error {
		return h.miner.advanceTime(d)
	})
	h.e.Require(err, "%s AdvanceTime %v", h.name, d)
}

// retryUntilPoolAllows runs op until it succeeds or the scenario's context
// expires. The beacon refuses to move time or rewind while the pool holds a
// transaction. One attempt would race whatever the nitro node is submitting.
// Any other failure is permanent and comes back on the first try.
func (h *L1Handle) retryUntilPoolAllows(what string, op func() error) error {
	err := defaultBackoff.until(h.e.Ctx, func() (bool, error) {
		err := op()
		if poolNotEmpty(err) {
			return false, nil
		}
		return err == nil, err
	})
	if err != nil {
		return fmt.Errorf("waiting for %s: %w", what, err)
	}
	return nil
}

// poolNotEmpty reports whether err is the beacon declining to act over a
// non-empty mempool, which waiting clears. The beacon builds both refusals with
// errors.New, leaving the message as the only thing to match on. A target that
// is not on the chain refuses through the same call and never clears.
func poolNotEmpty(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "pending block dirty") ||
		strings.Contains(msg, "could not adjust time on non-empty block")
}

// reorgTo rewinds the chain to hash and leaves the pool empty. Sealing is held
// off throughout. The transactions the pool reinjects for the abandoned blocks
// are therefore cleared before anything can mine them.
func (m *l1Miner) reorgTo(hash common.Hash) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Fork refuses while anything is pending.
	m.beacon.Rollback()
	if err := m.beacon.Fork(hash); err != nil {
		return fmt.Errorf("fork to %s: %w", hash, err)
	}
	// Sync is the barrier. The pool's reset for the new head, and the reinject
	// inside it, have both run once it returns.
	if err := m.pool.Sync(); err != nil {
		return fmt.Errorf("sync pool after fork to %s: %w", hash, err)
	}
	m.beacon.Rollback()
	return nil
}

// ReorgTo rewinds the parent chain to target and empties the L1 mempool, which
// is the point: geth's pool otherwise reinjects the transactions the abandoned
// blocks carried and the dev L1 mines them straight back.
//
// On return target is canonical and the test info's nonce counters match the
// chain. Emptying is indiscriminate. Anything a live node had in flight is
// dropped and has to be resubmitted. The miner may seal an empty block on top
// of target. Whether the node has noticed is a separate wait.
//
// ReorgTo fails the scenario unless it has WithInProcessL1, because upstream
// geth offers no way to empty its mempool.
func (h *L1Handle) ReorgTo(target *types.Header) {
	h.e.t.Helper()
	h.e.True(h.miner != nil, "%s ReorgTo needs WithInProcessL1, because an external L1 cannot empty its mempool", h.name)
	err := h.retryUntilPoolAllows("the L1 mempool to settle so the chain can rewind", func() error {
		return h.miner.reorgTo(target.Hash())
	})
	h.e.Require(err, "%s ReorgTo block %d", h.name, target.Number)
	h.e.Require(h.recalibrateNonces(), "%s ReorgTo recalibrate nonces", h.name)
}

// recalibrateNonces resets the test info's nonce counters to the chain's. The
// counters only ever climb. After a rewind PrepareTx would hand out a nonce
// past the account's own state. That transaction would never mine.
func (h *L1Handle) recalibrateNonces() error {
	for name, account := range h.Info.Accounts {
		if account.PrivateKey == nil {
			continue
		}
		nonce, err := h.Client.PendingNonceAt(h.e.Ctx, account.Address)
		if err != nil {
			return fmt.Errorf("PendingNonceAt %s: %w", name, err)
		}
		account.Nonce.Store(nonce)
	}
	return nil
}
