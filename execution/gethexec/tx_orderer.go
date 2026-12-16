// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// ordererStatus enumerates the reasons a block's tx orderer can stop yielding candidates.
type ordererStatus int

const (
	fetchedTx ordererStatus = iota
	exhaustedQueue
	blockSizeLimitReached
	blockGasLimitReached
	blockTimeLimitReached
	blockInterrupted
)

// nextTxFetcher supplies a block's tx candidates to the sequencing hooks one at a time.
type nextTxFetcher interface {
	// NextQueueItem yields the next block candidate, reporting the finishBlockReason otherwise.
	NextQueueItem(newHeader *types.Header, statedb *state.StateDB, remainingBlockSize int, blockGasLeft uint64) (txQueueItem, ordererStatus)

	// OnTxInclusion notifies the orderer that the last yielded tx made it into the block.
	OnTxInclusion(queueItem txQueueItem)
}

type nonceChecker struct {
	signer        types.Signer
	nonceCache    *nonceCache
	nonceFailures *nonceFailureCache
}

func newNonceChecker(signer types.Signer, nonceCache *nonceCache, nonceFailures *nonceFailureCache) *nonceChecker {
	return &nonceChecker{
		signer:        signer,
		nonceCache:    nonceCache,
		nonceFailures: nonceFailures,
	}
}

func (c *nonceChecker) sequenceable(newHeader *types.Header, statedb *state.StateDB, item txQueueItem) bool {
	if c == nil {
		return true
	}
	sender, err := types.Sender(c.signer, item.tx)
	if err != nil {
		item.returnResult(err)
		return false
	}
	var stateNonce uint64
	if c.nonceCache.Caching() {
		stateNonce = c.nonceCache.Get(newHeader, statedb, sender)
	} else {
		stateNonce = statedb.GetNonce(sender)
	}
	if item.tx.Nonce() == stateNonce {
		return true
	}
	nonceCacheRejectedCounter.Inc(1)
	nonceErr := NonceError{sender: sender, txNonce: item.tx.Nonce(), stateNonce: stateNonce}
	if nonceErr.txNonce > nonceErr.stateNonce {
		c.nonceFailures.Add(nonceErr, item)
	} else {
		item.returnResult(nonceErr)
	}
	return false
}

// fixedTxFetcher yields a pre-set candidate list.
type fixedTxFetcher struct {
	items     []txQueueItem
	exhausted []txQueueItem
	nonces    *nonceChecker
}

var _ nextTxFetcher = (*fixedTxFetcher)(nil)

func (f *fixedTxFetcher) NextQueueItem(newHeader *types.Header, statedb *state.StateDB, remainingBlockSize int, blockGasLeft uint64) (txQueueItem, ordererStatus) {
	for {
		if len(f.items) == 0 {
			if len(f.exhausted) > 0 {
				return txQueueItem{}, blockSizeLimitReached
			}
			return txQueueItem{}, exhaustedQueue
		}

		if blockGasLeft < params.TxGas {
			f.exhausted = append(f.exhausted, f.items...)
			f.items = nil
			return txQueueItem{}, blockGasLimitReached
		}

		// f.items must still hold the item while the check runs; a panic there would otherwise orphan it.
		item := f.items[0]
		sequenceable := f.nonces.sequenceable(newHeader, statedb, item)
		f.items = f.items[1:]
		if !sequenceable {
			continue
		}

		if item.txSize > remainingBlockSize {
			f.exhausted = append(f.exhausted, item)
			continue
		}

		return item, fetchedTx
	}
}

// OnTxInclusion is a no-op: the fixed fetcher doesn't react to inclusions.
func (f *fixedTxFetcher) OnTxInclusion(queueItem txQueueItem) {}

// TakeRemaining removes and returns the not-yet-yielded candidates.
func (f *fixedTxFetcher) TakeRemaining() []txQueueItem {
	items := f.items
	items = append(items, f.exhausted...)
	f.items = nil
	f.exhausted = nil
	return items
}

// txOrderer decides the tx order of one block. The sequencer creates an orderer per regular-tx
// block and drives it under the createBlockMutex, so implementations don't need to be
// thread-safe.
type txOrderer interface {
	// nextTxFetcher yields the candidates of the block armed by StartBlock one at a time.
	nextTxFetcher

	// StartBlock collects and orders the block's candidate txs, reporting whether there is
	// any work.
	StartBlock() (hasWork bool)

	// TakeRemaining removes and returns the never-yielded candidates for the caller to
	// dispose of.
	TakeRemaining() []txQueueItem

	// OnNonceGapResolved hands the orderer a parked tx whose nonce gap the last
	// inclusion just closed, so it can re-enter the block's candidates.
	OnNonceGapResolved(queueItem txQueueItem)

	// BlockInterval reports the time interval between the start of this block and the start of
	// the next one, it includes the time spent building the block.
	BlockInterval() time.Duration
}

// txOrdererConfig carries the constants fixed for one block that every tx orderer uses.
type txOrdererConfig struct {
	latestHeader         *types.Header
	baseFee              *big.Int
	maxBlockTxCandidates int
	maxBlockSpeed        time.Duration
	maxTxDataSize        int
	nonces               *nonceChecker
}

// txOrdererSequencer is the sequencer functionality the tx orderers depend on.
type txOrdererSequencer interface {
	// drainValidatedTxs drains and validates the pending txs for the next block, in priority
	// order.
	drainValidatedTxs(latestHeader *types.Header, baseFee *big.Int, maxQueueItems int) []txQueueItem
}

type fifoTxOrderer struct {
	txOrdererConfig
	seq          txOrdererSequencer
	pollInterval time.Duration
	sampling     sizeSampling
	started      bool
	fetcher      fixedTxFetcher
}

var _ txOrderer = (*fifoTxOrderer)(nil)

func newFIFOTxOrderer(seq txOrdererSequencer, config txOrdererConfig, fifoConfig FIFOConfig, pollInterval time.Duration, dataLimitedBlockStreak uint) *fifoTxOrderer {
	return &fifoTxOrderer{
		txOrdererConfig: config,
		seq:             seq,
		pollInterval:    pollInterval,
		sampling:        newSizeSampling(fifoConfig, config.maxTxDataSize, dataLimitedBlockStreak),
	}
}

// StartBlock drains the sequencer's pending txs as the block's candidates.
func (o *fifoTxOrderer) StartBlock() bool {
	items := o.seq.drainValidatedTxs(o.latestHeader, o.baseFee, o.maxBlockTxCandidates)
	o.fetcher = fixedTxFetcher{items: items, nonces: o.nonces}
	o.started = len(items) > 0
	if o.started {
		o.sampling.recordExponent()
	}
	return o.started
}

func (o *fifoTxOrderer) NextQueueItem(newHeader *types.Header, statedb *state.StateDB, remainingBlockSize int, blockGasLeft uint64) (txQueueItem, ordererStatus) {
	for {
		item, status := o.fetcher.NextQueueItem(newHeader, statedb, remainingBlockSize, blockGasLeft)
		switch status {
		case fetchedTx:
			if o.sampling.skip(item) {
				continue
			}
		case exhaustedQueue, blockSizeLimitReached:
			if skipped, ok := o.sampling.fallback(); ok {
				o.fetcher.items = append(o.fetcher.items, skipped...)
				continue
			}
		}
		return item, status
	}
}

func (o *fifoTxOrderer) OnTxInclusion(queueItem txQueueItem) {}

func (o *fifoTxOrderer) TakeRemaining() []txQueueItem {
	return append(o.fetcher.TakeRemaining(), o.sampling.takeSkipped()...)
}

// OnNonceGapResolved appends the revived tx to the block's candidates: its nonce is valid
// against the in-progress state, so it can follow its predecessor into the same block.
func (o *fifoTxOrderer) OnNonceGapResolved(queueItem txQueueItem) {
	o.fetcher.items = append(o.fetcher.items, queueItem)
}

// BlockInterval is the full block interval once StartBlock has found work; until then it is
// the idle poll cadence, matching the wait decideSequencingTurn uses when there is no pending work.
func (o *fifoTxOrderer) BlockInterval() time.Duration {
	if !o.started {
		return min(o.pollInterval, o.maxBlockSpeed)
	}

	return o.maxBlockSpeed
}
