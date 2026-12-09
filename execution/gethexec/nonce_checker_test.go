// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/arbitrum_types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

type nonceCheckerFixture struct {
	key       *ecdsa.PrivateKey
	sender    common.Address
	signer    types.Signer
	newHeader *types.Header
	statedb   *state.StateDB
	checker   *nonceChecker
}

func newNonceCheckerFixture(t *testing.T, stateNonce uint64, nonceCacheSize int) *nonceCheckerFixture {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	statedb.SetNonce(sender, stateNonce, tracing.NonceChangeUnspecified)
	signer := types.LatestSignerForChainID(big.NewInt(1))
	nonceFailures := newNonceFailureCache(16, func() time.Duration { return time.Hour })
	return &nonceCheckerFixture{
		key:       key,
		sender:    sender,
		signer:    signer,
		newHeader: &types.Header{ParentHash: common.Hash{1}},
		statedb:   statedb,
		checker:   newNonceChecker(signer, newNonceCache(nonceCacheSize), nonceFailures),
	}
}

func (f *nonceCheckerFixture) signedItem(t *testing.T, nonce uint64, tip int64, txSize int) (txQueueItem, chan submissionResult) {
	t.Helper()
	tx, err := types.SignNewTx(f.key, f.signer, &types.DynamicFeeTx{
		ChainID:   big.NewInt(1),
		Nonce:     nonce,
		GasFeeCap: big.NewInt(testBaseFee + 1000),
		GasTipCap: big.NewInt(tip),
		Gas:       21000,
	})
	if err != nil {
		t.Fatal(err)
	}
	resultChan := make(chan submissionResult, 2)
	item := newRegularTxQueueItem(context.Background(), tx, arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtBlockPersisted}, resultChan, false, 0)
	item.txSize = txSize
	return item, resultChan
}

func requireNoResult(t *testing.T, resultChan <-chan submissionResult, what string) {
	t.Helper()
	select {
	case res := <-resultChan:
		t.Fatalf("%s was resolved with %v, want no result", what, res.Err)
	default:
	}
}

func requireResult(t *testing.T, resultChan <-chan submissionResult, want error, what string) {
	t.Helper()
	select {
	case res := <-resultChan:
		if !errors.Is(res.Err, want) {
			t.Fatalf("%s got %v, want %v", what, res.Err, want)
		}
	default:
		t.Fatalf("%s was never resolved", what)
	}
}

func TestNonceCheckerSequenceable(t *testing.T) {
	for _, cacheSize := range []int{0, 16} {
		f := newNonceCheckerFixture(t, 3, cacheSize)

		current, currentChan := f.signedItem(t, 3, 0, 100)
		if !f.checker.sequenceable(f.newHeader, f.statedb, current) {
			t.Fatal("current nonce rejected")
		}
		requireNoResult(t, currentChan, "current-nonce tx")

		gap, gapChan := f.signedItem(t, 5, 0, 100)
		if f.checker.sequenceable(f.newHeader, f.statedb, gap) {
			t.Fatal("nonce gap accepted")
		}
		requireNoResult(t, gapChan, "nonce-gap tx")
		if failure, ok := f.checker.nonceFailures.Take(addressAndNonce{f.sender, 5}); !ok || failure.queueItem.tx.Hash() != gap.tx.Hash() {
			t.Fatal("nonce-gap tx is not in the nonce failure cache under its sender and nonce")
		}

		low, lowChan := f.signedItem(t, 2, 0, 100)
		if f.checker.sequenceable(f.newHeader, f.statedb, low) {
			t.Fatal("low nonce accepted")
		}
		requireResult(t, lowChan, core.ErrNonceTooLow, "nonce-too-low tx")

		unsigned, unsignedChan := makeTestQueueItem(t, 3, testBaseFee)
		if f.checker.sequenceable(f.newHeader, f.statedb, unsigned) {
			t.Fatal("unsigned tx accepted")
		}
		requireResult(t, unsignedChan, types.ErrInvalidChainId, "unsigned tx")
	}

	var noChecker *nonceChecker
	unsigned, _ := makeTestQueueItem(t, 3, testBaseFee)
	if !noChecker.sequenceable(nil, nil, unsigned) {
		t.Fatal("nil checker rejected an item")
	}
}

func TestFIFOTxOrdererChecksNoncesBeforeSize(t *testing.T) {
	f := newNonceCheckerFixture(t, 0, 16)
	gap, _ := f.signedItem(t, 1, 0, 1000)
	fits, _ := f.signedItem(t, 0, 0, 100)
	o := newTestFIFOTxOrderer(t, gap, fits)
	o.nonces = f.checker
	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}

	item, status := o.NextQueueItem(f.newHeader, f.statedb, 500, math.MaxUint64)
	if status != fetchedTx || item.tx.Hash() != fits.tx.Hash() {
		t.Fatalf("NextQueueItem = (%v, %v), want the fitting tx", item.tx.Nonce(), status)
	}
	if _, status := o.NextQueueItem(f.newHeader, f.statedb, 500, math.MaxUint64); status != exhaustedQueue {
		t.Fatalf("final NextQueueItem = %v, want exhaustedQueue (the gap tx must not count as exhausted)", status)
	}
	if f.checker.nonceFailures.Len() != 1 {
		t.Fatalf("nonce failure cache holds %d items, want the gap tx", f.checker.nonceFailures.Len())
	}
}

func TestPGATxOrdererChecksNoncesBeforeSize(t *testing.T) {
	f := newNonceCheckerFixture(t, 0, 16)
	gap, _ := f.signedItem(t, 1, 1000, 1000)
	fits, _ := f.signedItem(t, 0, 10, 100)
	o := newTestPGATxOrderer(newStubOrdererSequencer(gap, fits))
	o.nonces = f.checker
	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}

	item, status := o.NextQueueItem(f.newHeader, f.statedb, 500, math.MaxUint64)
	if status != fetchedTx || item.tx.Hash() != fits.tx.Hash() {
		t.Fatalf("NextQueueItem = (%v, %v), want the fitting tx", item.tx.Nonce(), status)
	}
	if f.checker.nonceFailures.Len() != 1 {
		t.Fatalf("nonce failure cache holds %d items, want the gap tx", f.checker.nonceFailures.Len())
	}
	if remaining := o.TakeRemaining(); len(remaining) != 0 {
		t.Fatalf("TakeRemaining returned %d items, want 0 (the gap tx left the heap)", len(remaining))
	}
}
