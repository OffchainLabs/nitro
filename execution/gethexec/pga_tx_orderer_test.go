// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/arbitrum_types"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// testPGARoundLength is the round length newTestPGATxOrderer uses: 250ms block / 2 rounds.
const testPGARoundLength = 125 * time.Millisecond

// makePGAQueueItem builds a queue item whose PGA priority is gasTipCap: the fee cap sits far
// enough above the test basefee that the tip is never cap-bound.
func makePGAQueueItem(t *testing.T, nonce uint64, gasTipCap int64) txQueueItem {
	t.Helper()
	tx := types.NewTx(&types.DynamicFeeTx{
		Nonce:     nonce,
		GasFeeCap: big.NewInt(testBaseFee + 1000),
		GasTipCap: big.NewInt(gasTipCap),
		Gas:       21000,
	})
	return newRegularTxQueueItem(context.Background(), tx, arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtBlockPersisted}, make(chan submissionResult, 2), false, 0)
}

// makeExpiredPGAQueueItem builds a queue item whose submission context is already cancelled,
// returning its result channel.
func makeExpiredPGAQueueItem(t *testing.T, nonce uint64, gasTipCap int64) (txQueueItem, <-chan submissionResult) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tx := types.NewTx(&types.DynamicFeeTx{
		Nonce:     nonce,
		GasFeeCap: big.NewInt(testBaseFee + 1000),
		GasTipCap: big.NewInt(gasTipCap),
		Gas:       21000,
	})
	resultChan := make(chan submissionResult, 2)
	item := newRegularTxQueueItem(ctx, tx, arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtBlockPersisted}, resultChan, false, 0)
	return item, resultChan
}

// testLatestHeader is the parent of the block the PGA tests build, testBlockNumber.
func testLatestHeader() *types.Header {
	return &types.Header{Number: big.NewInt(testBlockNumber - 1)}
}

// testPGAOrdererConfig is the shared orderer config for PGA tests: splitting its 250ms block
// into two rounds yields testPGARoundLength.
func testPGAOrdererConfig() txOrdererConfig {
	return txOrdererConfig{
		latestHeader:         testLatestHeader(),
		baseFee:              big.NewInt(testBaseFee),
		maxBlockTxCandidates: math.MaxInt,
		maxBlockSpeed:        2 * testPGARoundLength,
	}
}

func testPGAConfig(rounds uint) PGAConfig {
	config := DefaultPGAConfig
	config.RoundsPerBlock = rounds
	return config
}

func newTestPGATxOrderer(seq txOrdererSequencer) *pgaTxOrderer {
	return NewPGATxOrderer(context.Background(), seq, testPGAOrdererConfig(), testPGAConfig(2), nil)
}

// newTestPGATxOrdererWithRounds builds an orderer for a 300ms block split into the given number
// of rounds.
func newTestPGATxOrdererWithRounds(seq txOrdererSequencer, rounds uint) *pgaTxOrderer {
	config := testPGAOrdererConfig()
	config.maxBlockSpeed = 300 * time.Millisecond
	return NewPGATxOrderer(context.Background(), seq, config, testPGAConfig(rounds), nil)
}

// The PGARoundEnd goes out when the round ends, not when the block does.
func TestPGATxOrdererBroadcastsPGARoundEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broadcaster := &recordingBroadcaster{}
		config := testPGAOrdererConfig()
		o := NewPGATxOrderer(context.Background(), newStubOrdererSequencer(
			makePGAQueueItem(t, 0, 100),
			makePGAQueueItem(t, 1, 0),
		), config, testPGAConfig(2), broadcaster)
		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}

		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx {
			t.Fatalf("round-1 yield = %v, want fetchedTx", reason)
		}
		broadcaster.requirePGARoundEnds(t, testBlockNumber)

		// Round 1 expires.
		time.Sleep(testPGARoundLength + time.Millisecond)
		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx {
			t.Fatalf("round-2 yield = %v, want fetchedTx", reason)
		}
		broadcaster.requirePGARoundEnds(t, testBlockNumber, 1)

		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != exhaustedQueue {
			t.Fatalf("final NextQueueItem = %v, want exhaustedQueue", reason)
		}
		broadcaster.requirePGARoundEnds(t, testBlockNumber, 1, 2)
	})
}

// TakeRemaining runs in a deferred cleanup that can fire before StartBlock arms the mempool; it
// must report nothing instead of panicking.
func TestPGATxOrdererTakeRemainingBeforeStartBlock(t *testing.T) {
	o := newTestPGATxOrderer(newStubOrdererSequencer())
	if remaining := o.TakeRemaining(); len(remaining) != 0 {
		t.Fatalf("TakeRemaining before StartBlock returned %d items, want 0", len(remaining))
	}
}

func TestPGATxOrdererStartBlockEmpty(t *testing.T) {
	o := newTestPGATxOrderer(newStubOrdererSequencer())
	if o.StartBlock() {
		t.Fatal("StartBlock on empty = true, want false")
	}
}

func TestPGATxOrdererYieldsByPriority(t *testing.T) {
	items := []txQueueItem{
		makePGAQueueItem(t, 0, 5),
		makePGAQueueItem(t, 1, 20),
		makePGAQueueItem(t, 2, 10),
	}
	o := newTestPGATxOrderer(newStubOrdererSequencer(items...))

	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}
	for _, wantNonce := range []uint64{1, 2, 0} { // by tip: 20, 10, 5
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != wantNonce {
			t.Fatalf("yield = (nonce %d, %v), want nonce %d", item.tx.Nonce(), reason, wantNonce)
		}
	}
}

// A requeued tx re-enters the next block's auction with its accumulated boost folded into the
// priority and carried on the yielded item.
func TestPGATxOrdererStartBlockRestoresBoost(t *testing.T) {
	boosted := makePGAQueueItem(t, 0, 10)
	boosted.ApplyRoundBoundary(25) // accumulated in a previous block
	plain := makePGAQueueItem(t, 1, 20)
	o := newTestPGATxOrderer(newStubOrdererSequencer(boosted, plain))

	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}
	// boosted outranks plain: tip 10 + boost 25 > tip 20.
	first, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
	if reason != fetchedTx || first.tx.Nonce() != 0 {
		t.Fatalf("first yield = (nonce %d, %v), want the boosted tx", first.tx.Nonce(), reason)
	}
	if first.GetPriority() != 35 {
		t.Fatalf("yielded priority = %d, want 35 (tip 10 + boost 25)", first.GetPriority())
	}
}

// A popped tx too big for the remaining block space ends the block, even when a smaller tx
// that would fit is still queued: both leave through TakeRemaining in priority order.
func TestPGATxOrdererOversizedTxEndsBlock(t *testing.T) {
	oversized := makePGAQueueItem(t, 0, 20)
	oversized.txSize = 11
	fits := makePGAQueueItem(t, 1, 5)
	fits.txSize = 10
	o := newTestPGATxOrderer(newStubOrdererSequencer(oversized, fits))

	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}
	if _, reason := o.NextQueueItem(nil, nil, 10, math.MaxUint64); reason != blockSizeLimitReached {
		t.Fatalf("finish reason = %d, want blockSizeLimitReached on the oversized tx", reason)
	}
	if got := queueItemNonces(o.TakeRemaining()); !slices.Equal(got, []uint64{0, 1}) {
		t.Fatalf("TakeRemaining nonces = %v, want [0 1] (oversized tx re-queued at its priority)", got)
	}
}

// The oversized push-back keeps the tx's accumulated boost, so it re-enters the next block's
// auction where it left off.
func TestPGATxOrdererOversizedTxKeepsBoost(t *testing.T) {
	oversized := makePGAQueueItem(t, 0, 10)
	oversized.ApplyRoundBoundary(25) // accumulated in a previous block
	oversized.txSize = 11
	o := newTestPGATxOrderer(newStubOrdererSequencer(oversized))

	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}
	if _, reason := o.NextQueueItem(nil, nil, 10, math.MaxUint64); reason != blockSizeLimitReached {
		t.Fatalf("finish reason = %d, want blockSizeLimitReached on the oversized tx", reason)
	}
	remaining := o.TakeRemaining()
	if len(remaining) != 1 || remaining[0].tx.Nonce() != 0 {
		t.Fatalf("TakeRemaining returned %d items, want just the oversized tx", len(remaining))
	}
	if remaining[0].GetPriority() != 35 {
		t.Fatalf("re-queued priority = %d, want 35 (tip 10 + boost 25 preserved)", remaining[0].GetPriority())
	}
}

// A block sealed for data size boosts the leftovers by their size. The small tx earns nearly the
// full round boost while the tx filling the block earns none, so the small one leads the next auction.
func TestPGATxOrdererSizeSealedBlockBoostsBySize(t *testing.T) {
	const maxTxDataSize = 1000
	included := makePGAQueueItem(t, 0, 100)
	included.txSize = 100
	big := makePGAQueueItem(t, 1, 10)
	big.txSize = maxTxDataSize
	small := makePGAQueueItem(t, 2, 0)
	small.txSize = 10
	config := testPGAOrdererConfig()
	config.maxTxDataSize = maxTxDataSize
	o := NewPGATxOrderer(context.Background(), newStubOrdererSequencer(included, big, small), config, testPGAConfig(2), nil)

	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}
	item, reason := o.NextQueueItem(nil, nil, maxTxDataSize, math.MaxUint64)
	if reason != fetchedTx || item.tx.Nonce() != 0 {
		t.Fatalf("first yield = (nonce %d, %v), want the high-tip tx", item.tx.Nonce(), reason)
	}
	o.OnTxInclusion(item)

	// The big tx no longer fits, so the block ends and the round boost 100 / 4 = 25 is scaled by size.
	if _, reason := o.NextQueueItem(nil, nil, maxTxDataSize-included.txSize, math.MaxUint64); reason != blockSizeLimitReached {
		t.Fatalf("finish reason = %d, want blockSizeLimitReached", reason)
	}
	remaining := o.TakeRemaining()
	if got := queueItemNonces(remaining); !slices.Equal(got, []uint64{2, 1}) {
		t.Fatalf("TakeRemaining nonces = %v, want [2 1] (the small tx now outranks the big one)", got)
	}
	if got := remaining[0].GetPriority(); got != 24 {
		t.Fatalf("small tx priority = %d, want 24 (tip 0 + 25 * 9900 bips)", got)
	}
	if got := remaining[1].GetPriority(); got != 10 {
		t.Fatalf("big tx priority = %d, want 10 (tip 10 + no boost)", got)
	}
}

// The configured exponent reaches the mempool: a half-size leftover gets the whole round boost 25
// with the penalty disabled, half of it with a linear penalty, and a quarter with a quadratic one.
func TestPGATxOrdererSizePenaltyExponentFromConfig(t *testing.T) {
	const maxTxDataSize = 1000
	tests := []struct {
		exponent uint
		want     uint64
	}{{0, 25}, {1, 12}, {2, 6}}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("exponent %d", tt.exponent), func(t *testing.T) {
			included := makePGAQueueItem(t, 0, 100)
			included.txSize = maxTxDataSize / 2
			half := makePGAQueueItem(t, 1, 0)
			half.txSize = maxTxDataSize / 2
			config := testPGAOrdererConfig()
			config.maxTxDataSize = maxTxDataSize
			pgaConfig := testPGAConfig(2)
			pgaConfig.SizePenaltyExponent = tt.exponent
			o := NewPGATxOrderer(context.Background(), newStubOrdererSequencer(included, half), config, pgaConfig, nil)

			if !o.StartBlock() {
				t.Fatal("StartBlock = false, want true")
			}
			item, reason := o.NextQueueItem(nil, nil, maxTxDataSize, math.MaxUint64)
			if reason != fetchedTx || item.tx.Nonce() != 0 {
				t.Fatalf("first yield = (nonce %d, %v), want the high-tip tx", item.tx.Nonce(), reason)
			}
			o.OnTxInclusion(item)
			if _, reason := o.NextQueueItem(nil, nil, maxTxDataSize/2-1, math.MaxUint64); reason != blockSizeLimitReached {
				t.Fatalf("finish reason = %d, want blockSizeLimitReached", reason)
			}
			remaining := o.TakeRemaining()
			if len(remaining) != 1 || remaining[0].GetPriority() != tt.want {
				t.Fatalf("leftover = %v with priority %d, want priority %d", queueItemNonces(remaining), remaining[0].GetPriority(), tt.want)
			}
		})
	}
}

func TestPGATxOrdererGasSealedBlockBoostsFlat(t *testing.T) {
	const maxTxDataSize = 1000
	included := makePGAQueueItem(t, 0, 100)
	big := makePGAQueueItem(t, 1, 0)
	big.txSize = maxTxDataSize
	config := testPGAOrdererConfig()
	config.maxTxDataSize = maxTxDataSize
	o := NewPGATxOrderer(context.Background(), newStubOrdererSequencer(included, big), config, testPGAConfig(2), nil)

	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}
	item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
	if reason != fetchedTx || item.tx.Nonce() != 0 {
		t.Fatalf("first yield = (nonce %d, %v), want the high-tip tx", item.tx.Nonce(), reason)
	}
	o.OnTxInclusion(item)

	if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, params.TxGas-1); reason != blockGasLimitReached {
		t.Fatalf("finish reason = %d, want blockGasLimitReached", reason)
	}
	remaining := o.TakeRemaining()
	if len(remaining) != 1 || remaining[0].GetPriority() != 25 {
		t.Fatalf("leftover = %v with priority %d, want the big tx at 25 (tip 0 + flat 100 / 4)", queueItemNonces(remaining), remaining[0].GetPriority())
	}
}

// A tx that exactly fills the remaining block space is yielded: only a strictly bigger tx ends
// the block.
func TestPGATxOrdererExactFitTxYielded(t *testing.T) {
	item := makePGAQueueItem(t, 0, 10)
	item.txSize = 10
	o := newTestPGATxOrderer(newStubOrdererSequencer(item))

	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}
	if got, reason := o.NextQueueItem(nil, nil, 10, math.MaxUint64); reason != fetchedTx || got.tx.Nonce() != 0 {
		t.Fatalf("yield = (nonce %d, %v), want the exact-fit tx", got.tx.Nonce(), reason)
	}
}

// Running out of block gas ends the block: the gas limit is the stop reason, and the
// unsequenced tx leaves through TakeRemaining.
func TestPGATxOrdererGasLimitEndsBlock(t *testing.T) {
	o := newTestPGATxOrderer(newStubOrdererSequencer(makePGAQueueItem(t, 0, 10)))

	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}
	if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, params.TxGas-1); reason != blockGasLimitReached {
		t.Fatalf("finish reason = %d, want blockGasLimitReached with no gas left", reason)
	}
	if got := queueItemNonces(o.TakeRemaining()); !slices.Equal(got, []uint64{0}) {
		t.Fatalf("TakeRemaining nonces = %v, want [0]", got)
	}
}

// A mid-block round that expires advances to the next round: the still-queued txs earn the
// anti-starvation boost and keep flowing.
func TestPGATxOrdererRoundExpiryAdvancesAndBoosts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		included := makePGAQueueItem(t, 0, 100)
		leftover := makePGAQueueItem(t, 1, 0)
		o := newTestPGATxOrderer(newStubOrdererSequencer(included, leftover))

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("first yield = (nonce %d, %v), want the high-tip tx", item.tx.Nonce(), reason)
		}
		o.OnTxInclusion(item)

		// Round 1 expires with the leftover still queued: NextQueueItem advances to round 2 and
		// yields it, boosted by includedPriority / (2 * roundsPerBlock) = 100 / 4.
		time.Sleep(testPGARoundLength + time.Millisecond)
		item, reason = o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 1 {
			t.Fatalf("round-2 yield = (nonce %d, %v), want the boosted leftover", item.tx.Nonce(), reason)
		}
		if item.GetPriority() != 25 {
			t.Fatalf("leftover priority = %d, want 25 (tip 0 + boost 25)", item.GetPriority())
		}
	})
}

func TestPGATxOrdererDrainBoundSubtractsMempool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		seq := newStubOrdererSequencer(
			makePGAQueueItem(t, 0, 10),
			makePGAQueueItem(t, 1, 20),
		)
		config := testPGAOrdererConfig()
		config.maxBlockTxCandidates = 5
		o := NewPGATxOrderer(context.Background(), seq, config, testPGAConfig(2), nil)

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		// Round 1 expires with both txs still queued: the round-2 refill only asks for the
		// room left in the mempool.
		time.Sleep(testPGARoundLength + time.Millisecond)
		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx {
			t.Fatal("NextQueueItem = exhausted, want a yield in round 2")
		}
		if !slices.Equal(seq.drainLimits, []int{5, 3}) {
			t.Fatalf("drain bounds = %v, want [5 3]", seq.drainLimits)
		}
	})
}

// CurrentRound tracks the round yields come from: it starts at 1, advances at round boundaries,
// and a tx revived mid-round is yielded without moving it.
func TestPGATxOrdererCurrentRoundTracksYields(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		items := []txQueueItem{
			makePGAQueueItem(t, 0, 100),
			makePGAQueueItem(t, 1, 0),
		}
		o := newTestPGATxOrderer(newStubOrdererSequencer(items...))

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxInt)
		if reason != fetchedTx || o.CurrentRound() != 1 {
			t.Fatalf("round-1 yield = (round %d, %v), want round 1", o.CurrentRound(), reason)
		}
		o.OnTxInclusion(item)

		// Round 1 expires: the leftover is yielded in round 2.
		time.Sleep(testPGARoundLength + time.Millisecond)
		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxInt); reason != fetchedTx || o.CurrentRound() != 2 {
			t.Fatalf("round-2 yield = (round %d, %v), want round 2", o.CurrentRound(), reason)
		}

		// A tx revived mid-round is yielded in the active round.
		o.OnNonceGapResolved(makePGAQueueItem(t, 2, 10))
		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxInt); reason != fetchedTx || o.CurrentRound() != 2 {
			t.Fatalf("revived yield = (round %d, %v), want round 2", o.CurrentRound(), reason)
		}
	})
}

// When the last round expires the block ends, and the never-yielded txs keep their accumulated
// boost for the next block.
func TestPGATxOrdererLastRoundExpiryEndsBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		included := makePGAQueueItem(t, 0, 100)
		low := makePGAQueueItem(t, 1, 0)
		mid := makePGAQueueItem(t, 2, 5)
		o := newTestPGATxOrderer(newStubOrdererSequencer(included, low, mid))

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("first yield = (nonce %d, %v), want the high-tip tx", item.tx.Nonce(), reason)
		}
		o.OnTxInclusion(item)

		// Round 1 expires: advance to round 2, boosting both leftovers by 100 / 4 = 25.
		time.Sleep(testPGARoundLength + time.Millisecond)
		if item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx || item.tx.Nonce() != 2 {
			t.Fatalf("round-2 yield = (nonce %d, %v), want the mid-tip tx", item.tx.Nonce(), reason)
		}

		// Round 2 is the last: when it expires the block is over, even with a tx still queued.
		time.Sleep(testPGARoundLength + time.Millisecond)
		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != blockTimeLimitReached {
			t.Fatalf("finish reason = %d, want blockTimeLimitReached after the last round expired", reason)
		}
		remaining := o.TakeRemaining()
		if len(remaining) != 1 || remaining[0].tx.Nonce() != 1 {
			t.Fatalf("TakeRemaining returned %d items, want just the low-tip tx", len(remaining))
		}
		if remaining[0].GetPriority() != 25 {
			t.Fatalf("leftover priority = %d, want 25 (tip 0 + boost 25)", remaining[0].GetPriority())
		}
	})
}

// When the queue empties mid-round, NextQueueItem waits out the round boundary and drains the
// txs that arrived in the meantime; after the last round it reports the end of the block.
func TestPGATxOrdererAdvancesRoundWhenQueueEmpties(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		seq := newStubOrdererSequencer(makePGAQueueItem(t, 0, 10))
		o := newTestPGATxOrderer(seq)

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		if item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("first yield = (nonce %d, %v), want nonce 0", item.tx.Nonce(), reason)
		}

		// A new tx arrives mid-round; the empty queue makes NextQueueItem wait for the round
		// boundary and drain it.
		seq.batches = append(seq.batches, []txQueueItem{makePGAQueueItem(t, 1, 10)})
		start := time.Now()
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 1 {
			t.Fatalf("second yield = (nonce %d, %v), want the round-2 tx", item.tx.Nonce(), reason)
		}
		if waited := time.Since(start); waited != testPGARoundLength {
			t.Fatalf("NextQueueItem waited %v, want the round boundary at %v", waited, testPGARoundLength)
		}

		// Round 2 is the last: once the queue empties again the block is over, immediately.
		start = time.Now()
		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != exhaustedQueue {
			t.Fatalf("finish reason = %d, want exhaustedQueue past the last round", reason)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("NextQueueItem waited %v on the last round, want immediate return", waited)
		}
	})
}

// A cancelled sequencer context aborts the round wait and ends the block immediately.
func TestPGATxOrdererCtxCancelEndsBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		seq := newStubOrdererSequencer(makePGAQueueItem(t, 0, 10))
		o := NewPGATxOrderer(ctx, seq, testPGAOrdererConfig(), testPGAConfig(2), nil)

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		if item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("first yield = (nonce %d, %v), want nonce 0", item.tx.Nonce(), reason)
		}

		// The empty queue would normally wait out round 1; cancellation aborts the wait instead.
		cancel()
		start := time.Now()
		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != blockInterrupted {
			t.Fatalf("finish reason = %d, want blockInterrupted after context cancellation", reason)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("NextQueueItem waited %v after cancellation, want immediate return", waited)
		}
	})
}

// An idle round does not end the block: NextQueueItem keeps waiting out round boundaries and
// picks up txs arriving in any later round.
func TestPGATxOrdererWaitsThroughIdleRounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const roundLength = 100 * time.Millisecond // 300ms block / 3 rounds
		seq := newStubOrdererSequencerWithBatches(
			[]txQueueItem{makePGAQueueItem(t, 0, 10)},
			nil, // round 2 idle
			[]txQueueItem{makePGAQueueItem(t, 1, 10)}, // round 3 delivers
		)
		o := newTestPGATxOrdererWithRounds(seq, 3)

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		if item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("first yield = (nonce %d, %v), want nonce 0", item.tx.Nonce(), reason)
		}

		// Round 2's drain is empty; the orderer waits through it and yields round 3's arrival.
		start := time.Now()
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 1 {
			t.Fatalf("yield = (nonce %d, %v), want the round-3 tx", item.tx.Nonce(), reason)
		}
		if waited := time.Since(start); waited != 2*roundLength {
			t.Fatalf("NextQueueItem waited %v, want two round boundaries at %v", waited, 2*roundLength)
		}
	})
}

// With no arrivals at all, the block still runs out its full schedule and ends via the last
// round rather than the first empty one.
func TestPGATxOrdererEndsBlockAfterIdleRounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const roundLength = 100 * time.Millisecond // 300ms block / 3 rounds
		seq := newStubOrdererSequencer(makePGAQueueItem(t, 0, 10))
		o := newTestPGATxOrdererWithRounds(seq, 3)

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		if item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("first yield = (nonce %d, %v), want nonce 0", item.tx.Nonce(), reason)
		}

		start := time.Now()
		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != exhaustedQueue {
			t.Fatalf("finish reason = %d, want exhaustedQueue with nothing queued", reason)
		}
		if waited := time.Since(start); waited != 2*roundLength {
			t.Fatalf("NextQueueItem waited %v, want the remaining rounds at %v", waited, 2*roundLength)
		}
	})
}

// Boost derives only from included txs: a yielded-but-never-included tx contributes nothing.
func TestPGATxOrdererNoBoostWithoutInclusion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		items := []txQueueItem{
			makePGAQueueItem(t, 0, 100),
			makePGAQueueItem(t, 1, 0),
		}
		o := newTestPGATxOrderer(newStubOrdererSequencer(items...))

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		// The high-tip tx is yielded but OnTxInclusion is never called (as if the hooks failed it).
		if item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("first yield = (nonce %d, %v), want the high-tip tx", item.tx.Nonce(), reason)
		}

		time.Sleep(testPGARoundLength + time.Millisecond)
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 1 {
			t.Fatalf("round-2 yield = (nonce %d, %v), want the leftover", item.tx.Nonce(), reason)
		}
		if item.GetPriority() != 0 {
			t.Fatalf("leftover priority = %d, want 0 (no boost without an inclusion)", item.GetPriority())
		}
	})
}

// When every drained tx is rejected at push (fee cap below basefee), StartBlock reports no work
// and each tx gets its error.
func TestPGATxOrdererStartBlockAllFeeCapRejected(t *testing.T) {
	first, firstResult := makeTestQueueItem(t, 0, testBaseFee-1)
	second, secondResult := makeTestQueueItem(t, 1, testBaseFee-1)
	o := newTestPGATxOrderer(newStubOrdererSequencer(first, second))

	if o.StartBlock() {
		t.Fatal("StartBlock = true with only rejected txs, want false")
	}
	for i, resultChan := range []<-chan submissionResult{firstResult, secondResult} {
		select {
		case res := <-resultChan:
			if !errors.Is(res.Err, core.ErrFeeCapTooLow) {
				t.Fatalf("tx %d result = %v, want fee-cap-too-low", i, res.Err)
			}
		default:
			t.Fatalf("tx %d got no result, want fee-cap-too-low", i)
		}
	}
}

// A tx included in the last round still boosts the leftovers before the block ends, so they
// carry it into the next block's auction.
func TestPGATxOrdererLastRoundInclusionBoostsLeftovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		items := []txQueueItem{
			makePGAQueueItem(t, 0, 100),
			makePGAQueueItem(t, 1, 0),
			makePGAQueueItem(t, 2, 5),
		}
		o := newTestPGATxOrderer(newStubOrdererSequencer(items...))

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("first yield = (nonce %d, %v), want the high-tip tx", item.tx.Nonce(), reason)
		}
		o.OnTxInclusion(item)

		// Round 1 expires: both leftovers gain 100 / 4 = 25; the mid tip is yielded and included
		// at priority 5 + 25 = 30.
		time.Sleep(testPGARoundLength + time.Millisecond)
		item, reason = o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 2 {
			t.Fatalf("round-2 yield = (nonce %d, %v), want the mid-tip tx", item.tx.Nonce(), reason)
		}
		o.OnTxInclusion(item)

		// The last round expires: the block ends, but not before the round-2 inclusion boosts the
		// leftover by 30 / 4 = 7 on top of its earlier 25.
		time.Sleep(testPGARoundLength + time.Millisecond)
		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != blockTimeLimitReached {
			t.Fatalf("finish reason = %d, want blockTimeLimitReached after the last round expired", reason)
		}
		remaining := o.TakeRemaining()
		if len(remaining) != 1 || remaining[0].tx.Nonce() != 1 {
			t.Fatalf("TakeRemaining returned %v, want just the low-tip tx", queueItemNonces(remaining))
		}
		if remaining[0].GetPriority() != 32 {
			t.Fatalf("leftover priority = %d, want 25 + 7 = 32 (tip 0)", remaining[0].GetPriority())
		}
	})
}

// A single-round block never waits: once its round expires the block is over, and the leftover
// boost uses the 2*roundsPerBlock divisor.
func TestPGATxOrdererSingleRoundPerBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const roundLength = 300 * time.Millisecond // 300ms block / 1 round
		items := []txQueueItem{
			makePGAQueueItem(t, 0, 100),
			makePGAQueueItem(t, 1, 0),
		}
		seq := newStubOrdererSequencer(items...)
		o := newTestPGATxOrdererWithRounds(seq, 1)

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("first yield = (nonce %d, %v), want the high-tip tx", item.tx.Nonce(), reason)
		}
		o.OnTxInclusion(item)

		// The only round is the last: expiry ends the block immediately, with the leftover
		// boosted by 100 / 2.
		time.Sleep(roundLength + time.Millisecond)
		start := time.Now()
		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != blockTimeLimitReached {
			t.Fatalf("finish reason = %d, want blockTimeLimitReached after the only round expired", reason)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("NextQueueItem waited %v on a single-round block, want immediate return", waited)
		}
		remaining := o.TakeRemaining()
		if len(remaining) != 1 || remaining[0].tx.Nonce() != 1 {
			t.Fatalf("TakeRemaining returned %v, want just the low-tip tx", queueItemNonces(remaining))
		}
		if remaining[0].GetPriority() != 50 {
			t.Fatalf("leftover priority = %d, want 100 / 2 = 50 (tip 0)", remaining[0].GetPriority())
		}
	})
}

// Entries dropped as expired do not end the block: the orderer treats the emptied queue like an
// idle round and keeps waiting for arrivals.
func TestPGATxOrdererExpiredEntriesDontEndBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expired, expiredResult := makeExpiredPGAQueueItem(t, 0, 10)
		seq := newStubOrdererSequencerWithBatches(
			[]txQueueItem{expired},
			[]txQueueItem{makePGAQueueItem(t, 1, 10)},
		)
		o := newTestPGATxOrderer(seq)

		// The expired entry still counts as work: it is only dropped lazily at Pop.
		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}

		// Pop drops the expired entry; the orderer waits out round 1 and yields round 2's arrival.
		start := time.Now()
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 1 {
			t.Fatalf("yield = (nonce %d, %v), want the round-2 tx", item.tx.Nonce(), reason)
		}
		if waited := time.Since(start); waited != testPGARoundLength {
			t.Fatalf("NextQueueItem waited %v, want the round boundary at %v", waited, testPGARoundLength)
		}
		select {
		case res := <-expiredResult:
			if !errors.Is(res.Err, context.Canceled) {
				t.Fatalf("expired tx result = %v, want context.Canceled", res.Err)
			}
		default:
			t.Fatal("expired tx got no result, want context.Canceled")
		}
	})
}

// A tx revived from the nonce-failure cache joins the auction mid-round: it is yielded without
// waiting for a round boundary, entering fresh with no boost.
func TestPGATxOrdererNonceGapResolvedJoinsCurrentRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newTestPGATxOrderer(newStubOrdererSequencer(makePGAQueueItem(t, 0, 100)))

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("first yield = (nonce %d, %v), want nonce 0", item.tx.Nonce(), reason)
		}
		o.OnTxInclusion(item)

		o.OnNonceGapResolved(makePGAQueueItem(t, 1, 10))

		start := time.Now()
		item, reason = o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 1 {
			t.Fatalf("yield = (nonce %d, %v), want the revived tx", item.tx.Nonce(), reason)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("NextQueueItem waited %v for the revived tx, want a mid-round yield", waited)
		}
		if item.GetPriority() != 10 {
			t.Fatalf("revived priority = %d, want the bare tip 10 (re-enters fresh, no boost)", item.GetPriority())
		}
	})
}

// A revived tx competes in the current round by fee, slotting between the queued leftovers.
func TestPGATxOrdererNonceGapResolvedCompetesByFee(t *testing.T) {
	items := []txQueueItem{
		makePGAQueueItem(t, 0, 20),
		makePGAQueueItem(t, 1, 5),
	}
	o := newTestPGATxOrderer(newStubOrdererSequencer(items...))

	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}
	o.OnNonceGapResolved(makePGAQueueItem(t, 2, 10))

	for _, wantNonce := range []uint64{0, 2, 1} { // by tip: 20, 10, 5
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != wantNonce {
			t.Fatalf("yield = (nonce %d, %v), want nonce %d", item.tx.Nonce(), reason, wantNonce)
		}
	}
}

// A revived tx that is never yielded ends the block in TakeRemaining, re-queued like any other
// leftover.
func TestPGATxOrdererNonceGapResolvedLeftoverInTakeRemaining(t *testing.T) {
	o := newTestPGATxOrderer(newStubOrdererSequencer(makePGAQueueItem(t, 0, 10)))

	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}
	o.OnNonceGapResolved(makePGAQueueItem(t, 1, 5))

	remaining := o.TakeRemaining()
	if got := queueItemNonces(remaining); !slices.Equal(got, []uint64{0, 1}) {
		t.Fatalf("TakeRemaining nonces = %v, want [0 1]", got)
	}
}

// A revived tx whose fee cap sits below the block basefee is rejected at push, reporting the
// fee-cap error to its submitter.
func TestPGATxOrdererNonceGapResolvedFeeCapRejected(t *testing.T) {
	o := newTestPGATxOrderer(newStubOrdererSequencer(makePGAQueueItem(t, 0, 10)))

	if !o.StartBlock() {
		t.Fatal("StartBlock = false, want true")
	}
	revived, revivedResult := makeTestQueueItem(t, 1, testBaseFee-1)
	o.OnNonceGapResolved(revived)

	select {
	case res := <-revivedResult:
		if !errors.Is(res.Err, core.ErrFeeCapTooLow) {
			t.Fatalf("revived tx result = %v, want fee-cap-too-low", res.Err)
		}
	default:
		t.Fatal("revived tx got no result, want fee-cap-too-low")
	}
}

// A later-round drain whose txs are all rejected reports each error and keeps the block open for
// the rounds that remain.
func TestPGATxOrdererMidBlockRejectedDrainKeepsWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const roundLength = 100 * time.Millisecond // 300ms block / 3 rounds
		rejected, rejectedResult := makeTestQueueItem(t, 1, testBaseFee-1)
		seq := newStubOrdererSequencerWithBatches(
			[]txQueueItem{makePGAQueueItem(t, 0, 10)},
			[]txQueueItem{rejected},
			[]txQueueItem{makePGAQueueItem(t, 2, 10)},
		)
		o := newTestPGATxOrdererWithRounds(seq, 3)

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		if item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("first yield = (nonce %d, %v), want nonce 0", item.tx.Nonce(), reason)
		}

		// Round 2's only arrival is rejected at push; the orderer reports it and waits for round 3.
		start := time.Now()
		item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64)
		if reason != fetchedTx || item.tx.Nonce() != 2 {
			t.Fatalf("yield = (nonce %d, %v), want the round-3 tx", item.tx.Nonce(), reason)
		}
		if waited := time.Since(start); waited != 2*roundLength {
			t.Fatalf("NextQueueItem waited %v, want two round boundaries at %v", waited, 2*roundLength)
		}
		select {
		case res := <-rejectedResult:
			if !errors.Is(res.Err, core.ErrFeeCapTooLow) {
				t.Fatalf("rejected tx result = %v, want fee-cap-too-low", res.Err)
			}
		default:
			t.Fatal("rejected tx got no result, want fee-cap-too-low")
		}
	})
}

// A no-work block never leaves round 1, so the sequencer retries on the round cadence.
func TestPGATxOrdererBlockIntervalNoWork(t *testing.T) {
	o := newTestPGATxOrderer(newStubOrdererSequencer())

	if o.StartBlock() {
		t.Fatal("StartBlock on empty = true, want false")
	}
	if got := o.BlockInterval(); got != testPGARoundLength {
		t.Fatalf("BlockInterval = %v, want one round at %v", got, testPGARoundLength)
	}
}

func TestPGATxOrdererBlockIntervalAllRounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		seq := newStubOrdererSequencer(makePGAQueueItem(t, 0, 10))
		o := newTestPGATxOrdererWithRounds(seq, 3)

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		if item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("yield = (nonce %d, %v), want nonce 0", item.tx.Nonce(), reason)
		}
		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != exhaustedQueue {
			t.Fatalf("finish reason = %d, want exhaustedQueue with nothing queued", reason)
		}
		if got := o.BlockInterval(); got != 300*time.Millisecond {
			t.Fatalf("BlockInterval = %v, want the full block time 300ms", got)
		}
	})
}

func TestPGATxOrdererBlockIntervalPartialBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const roundLength = 60 * time.Millisecond // 300ms block / 5 rounds
		oversized := makePGAQueueItem(t, 2, 10)
		oversized.txSize = 11
		seq := newStubOrdererSequencerWithBatches(
			[]txQueueItem{makePGAQueueItem(t, 0, 10)},
			[]txQueueItem{makePGAQueueItem(t, 1, 10)},
			[]txQueueItem{oversized},
		)
		o := newTestPGATxOrdererWithRounds(seq, 5)

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		// Rounds 1 and 2 each yield their drained tx; round 3's arrival doesn't fit and ends the block.
		for _, wantNonce := range []uint64{0, 1} {
			if item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx || item.tx.Nonce() != wantNonce {
				t.Fatalf("yield = (nonce %d, %v), want nonce %d", item.tx.Nonce(), reason, wantNonce)
			}
		}
		if _, reason := o.NextQueueItem(nil, nil, 10, math.MaxUint64); reason != blockSizeLimitReached {
			t.Fatalf("finish reason = %d, want blockSizeLimitReached on the oversized tx", reason)
		}
		if got := o.BlockInterval(); got != 3*roundLength {
			t.Fatalf("BlockInterval = %v, want three rounds at %v", got, 3*roundLength)
		}
	})
}

func TestPGATxOrdererBlockIntervalPartialFirstRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		oversized := makePGAQueueItem(t, 0, 10)
		oversized.txSize = 11
		o := newTestPGATxOrderer(newStubOrdererSequencer(oversized))

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		if _, reason := o.NextQueueItem(nil, nil, 10, math.MaxUint64); reason != blockSizeLimitReached {
			t.Fatalf("finish reason = %d, want blockSizeLimitReached on the oversized tx", reason)
		}
		if got := o.BlockInterval(); got != testPGARoundLength {
			t.Fatalf("BlockInterval = %v, want one round at %v", got, testPGARoundLength)
		}
	})
}

func TestPGATxOrdererBlockIntervalOverrun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newTestPGATxOrderer(newStubOrdererSequencer(makePGAQueueItem(t, 0, 10)))

		if !o.StartBlock() {
			t.Fatal("StartBlock = false, want true")
		}
		if item, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != fetchedTx || item.tx.Nonce() != 0 {
			t.Fatalf("yield = (nonce %d, %v), want nonce 0", item.tx.Nonce(), reason)
		}

		time.Sleep(500 * time.Millisecond)
		start := time.Now()
		if _, reason := o.NextQueueItem(nil, nil, math.MaxInt, math.MaxUint64); reason != exhaustedQueue {
			t.Fatalf("finish reason = %d, want exhaustedQueue past the schedule", reason)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("NextQueueItem waited %v after the overrun, want immediate return", waited)
		}
		if got := o.BlockInterval(); got != 250*time.Millisecond {
			t.Fatalf("BlockInterval = %v, want MaxBlockSpeed (250ms) despite the overrun", got)
		}
	})
}
