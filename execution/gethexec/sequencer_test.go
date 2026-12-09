// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"context"
	"errors"
	"math"
	"math/big"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/arbitrum_types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/execution"
	"github.com/offchainlabs/nitro/util/changefeed/changefeedtest"
	"github.com/offchainlabs/nitro/util/headerreader"
)

func TestSequencerConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		modify  func(*SequencerConfig)
		wantErr bool
	}{
		{"default config", func(c *SequencerConfig) {}, false},
		{"forced fifo", func(c *SequencerConfig) {
			c.PGA.DangerousForceFIFO = true
		}, false},
		{"timeboost enabled", func(c *SequencerConfig) {
			c.Timeboost.Enable = true
		}, false},
		{"forced fifo and timeboost enabled", func(c *SequencerConfig) {
			c.PGA.DangerousForceFIFO = true
			c.Timeboost.Enable = true
		}, false},
		{"zero value pga config", func(c *SequencerConfig) {
			c.PGA = PGAConfig{}
		}, true},
		{"zero rounds per block", func(c *SequencerConfig) {
			c.PGA.RoundsPerBlock = 0
		}, true},
		{"one round per block", func(c *SequencerConfig) {
			c.PGA.RoundsPerBlock = 1
		}, false},
		{"many rounds per block", func(c *SequencerConfig) {
			c.Enable = true
			c.MaxBlockSpeed = 250 * time.Millisecond
			c.PGA.RoundsPerBlock = 6
		}, false},
		{"size penalty disabled", func(c *SequencerConfig) {
			c.PGA.SizePenaltyExponent = 0
		}, false},
		{"cubic size penalty", func(c *SequencerConfig) {
			c.PGA.SizePenaltyExponent = 3
		}, false},
		{"max size penalty exponent", func(c *SequencerConfig) {
			c.PGA.SizePenaltyExponent = MaxPGASizePenaltyExponent
		}, false},
		{"size penalty exponent above max", func(c *SequencerConfig) {
			c.PGA.SizePenaltyExponent = MaxPGASizePenaltyExponent + 1
		}, true},
		{"max size sampling exponent", func(c *SequencerConfig) {
			c.FIFO.SizeSamplingMaxExponent = MaxFIFOSizeSamplingExponent
		}, false},
		{"size sampling exponent above max", func(c *SequencerConfig) {
			c.FIFO.SizeSamplingMaxExponent = MaxFIFOSizeSamplingExponent + 1
		}, true},
		{"size sampling min tx size at zero", func(c *SequencerConfig) {
			c.FIFO.SizeSamplingMinTxSize = 0
		}, false},
		{"size sampling min tx size at max tx data size", func(c *SequencerConfig) {
			c.FIFO.SizeSamplingMinTxSize = c.MaxTxDataSize
		}, false},
		{"negative size sampling min tx size", func(c *SequencerConfig) {
			c.FIFO.SizeSamplingMinTxSize = -1
		}, true},
		{"size sampling min tx size above max tx data size", func(c *SequencerConfig) {
			c.FIFO.SizeSamplingMinTxSize = c.MaxTxDataSize + 1
		}, true},
		{"round length below 5ms", func(c *SequencerConfig) {
			c.MaxBlockSpeed = 10 * time.Millisecond
			c.PGA.RoundsPerBlock = 6
		}, true},
		{"zero max block tx candidates", func(c *SequencerConfig) {
			c.MaxBlockTxCandidates = 0
		}, true},
		{"negative max block tx candidates", func(c *SequencerConfig) {
			c.MaxBlockTxCandidates = -1
		}, true},
		{"zero queue size", func(c *SequencerConfig) {
			c.QueueSize = 0
		}, true},
		{"negative queue size", func(c *SequencerConfig) {
			c.QueueSize = -1
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultSequencerConfig
			tt.modify(&c)
			err := c.Validate()
			if tt.wantErr && err == nil {
				t.Error("expected validation error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected validation error: %v", err)
			}
		})
	}
}

func TestPGARoundLength(t *testing.T) {
	if got := pgaRoundLength(250*time.Millisecond, 2); got != 125*time.Millisecond {
		t.Errorf("expected round length 125ms, got %v", got)
	}
}

// TestEndSequencingDelayedCommitOutcome verifies that the delayed-message pop
// is keyed on the commit outcome reported to EndSequencing, not on the staged
// result: a failed durable write leaves the message queued for retry, a
// successful one pops it.
func TestEndSequencingDelayedCommitOutcome(t *testing.T) {
	newSequencerWithPendingDelayedCommit := func(t *testing.T) *Sequencer {
		engine := &ExecutionEngine{}
		engine.delayedMsgs.Push(&delayedMsg{msgIdx: 7})
		engine.waitingForFilteredTx = &FilteredTxWaitState{DelayedMsgIdx: 7}
		configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
		seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		seq.pendingDelayedMsgCommit = true
		return seq
	}

	t.Run("failed commit leaves message queued", func(t *testing.T) {
		seq := newSequencerWithPendingDelayedCommit(t)
		changed, unsubscribe := seq.execEngine.SubscribeWaitingForFilteredTx(t)
		defer unsubscribe()
		seq.EndSequencing(context.Background(), errors.New("durable write failed"))
		changefeedtest.RequireNoSignal(t, changed, "halt state after a failed commit")
		if seq.pendingDelayedMsgCommit {
			t.Error("pendingDelayedMsgCommit should be cleared")
		}
		if seq.execEngine.delayedMsgs.Len() != 1 {
			t.Error("delayed message should stay queued for retry after a failed commit")
		}
		if seq.execEngine.waitingForFilteredTx == nil {
			t.Error("filtered-tx halt should not be considered resolved by a failed commit")
		}
	})

	t.Run("successful commit pops message", func(t *testing.T) {
		seq := newSequencerWithPendingDelayedCommit(t)
		changed, unsubscribe := seq.execEngine.SubscribeWaitingForFilteredTx(t)
		defer unsubscribe()
		seq.EndSequencing(context.Background(), nil)
		changefeedtest.RequireSignal(t, changed, "halt resolved by a successful commit")
		if seq.pendingDelayedMsgCommit {
			t.Error("pendingDelayedMsgCommit should be cleared")
		}
		if seq.execEngine.delayedMsgs.Len() != 0 {
			t.Error("delayed message should be popped after a successful commit")
		}
		if seq.execEngine.waitingForFilteredTx != nil {
			t.Error("filtered-tx halt should be resolved by a successful commit")
		}
	})
}

// EndSequencing must consume the staged queue-item results on every path;
// a leftover struct would be re-processed by a later no-op turn's
// EndSequencing(nil).
func TestEndSequencingClearsPendingQueueItemsResults(t *testing.T) {
	tests := []struct {
		name        string
		errWhileSeq error
	}{
		{"retry", execution.ErrRetrySequencer},
		{"success", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			engine := &ExecutionEngine{}
			configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
			seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			seq.pendingQueueItemsResults = &pendingQueueItemsResults{hooks: &FullSequencingHooks{}}

			seq.EndSequencing(context.Background(), tt.errWhileSeq)

			if seq.pendingQueueItemsResults != nil {
				t.Error("pendingQueueItemsResults should be cleared by EndSequencing")
			}
		})
	}
}

func TestEndSequencingTracksDataLimitedBlockStreak(t *testing.T) {
	engine := &ExecutionEngine{}
	configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	endBlock := func(status ordererStatus, txErr, errWhileSequencing error) {
		seq.pendingQueueItemsResults = &pendingQueueItemsResults{
			hooks: &FullSequencingHooks{
				ordererStatus: status,
				sequencedTxs:  []sequencedTx{{queueItem: txQueueItem{resultChan: make(chan submissionResult, 2), returnedResult: &atomic.Bool{}}, err: txErr}},
			},
		}
		seq.EndSequencing(context.Background(), errWhileSequencing)
	}
	endDataLimitedBlocks := func(count uint) {
		for range count {
			endBlock(blockSizeLimitReached, nil, nil)
		}
		if seq.dataLimitedBlockStreak != count {
			t.Fatalf("streak after %d data-limited blocks = %d, want %d", count, seq.dataLimitedBlockStreak, count)
		}
	}

	endDataLimitedBlocks(2)
	endBlock(exhaustedQueue, nil, nil)
	if seq.dataLimitedBlockStreak != 0 {
		t.Fatalf("streak after a non-data-limited block = %d, want 0", seq.dataLimitedBlockStreak)
	}

	endDataLimitedBlocks(2)
	endBlock(blockSizeLimitReached, errors.New("tx failed"), nil)
	if seq.dataLimitedBlockStreak != 0 {
		t.Fatalf("streak after a block with no successful tx = %d, want 0", seq.dataLimitedBlockStreak)
	}

	endDataLimitedBlocks(2)
	endBlock(blockSizeLimitReached, nil, execution.ErrRetrySequencer)
	if seq.dataLimitedBlockStreak != 0 {
		t.Fatalf("streak after a block the consensus side rejected = %d, want 0", seq.dataLimitedBlockStreak)
	}

	endDataLimitedBlocks(2)
	endBlock(blockSizeLimitReached, nil, errors.New("write failed"))
	if seq.dataLimitedBlockStreak != 0 {
		t.Fatalf("streak after a block that failed to commit = %d, want 0", seq.dataLimitedBlockStreak)
	}

	endDataLimitedBlocks(2)
	seq.pendingQueueItemsResults = nil
	seq.EndSequencing(context.Background(), nil)
	if seq.dataLimitedBlockStreak != 2 {
		t.Fatalf("streak after EndSequencing with no pending results = %d, want unchanged 2", seq.dataLimitedBlockStreak)
	}
}

func TestEndSequencingRoutesStagedQueueItems(t *testing.T) {
	newSeqWithStagedItem := func(t *testing.T) (*Sequencer, <-chan submissionResult) {
		engine := &ExecutionEngine{}
		configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
		seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		resultChan := make(chan submissionResult, 2)
		seq.pendingQueueItemsResults = &pendingQueueItemsResults{
			hooks: &FullSequencingHooks{
				sequencedTxs: []sequencedTx{{queueItem: txQueueItem{resultChan: resultChan, returnedResult: &atomic.Bool{}}}},
			},
		}
		return seq, resultChan
	}

	t.Run("retry without forwarder re-queues the item", func(t *testing.T) {
		seq, resultChan := newSeqWithStagedItem(t)

		seq.EndSequencing(context.Background(), execution.ErrRetrySequencer)

		if seq.txRetryQueue.Len() != 1 {
			t.Fatalf("staged item should be re-queued for retry, txRetryQueue len = %d", seq.txRetryQueue.Len())
		}
		select {
		case res := <-resultChan:
			t.Errorf("item should be retried, not returned to submitter; got result %v", res.Err)
		default:
		}
	})

	t.Run("retry with forwarder re-queues the item without forwarding", func(t *testing.T) {
		seq, resultChan := newSeqWithStagedItem(t)
		seq.forwarder = &TxForwarder{}

		seq.EndSequencing(context.Background(), execution.ErrRetrySequencer)

		if seq.txRetryQueue.Len() != 1 {
			t.Fatalf("staged item should be re-queued for the backgroundForwarder, txRetryQueue len = %d", seq.txRetryQueue.Len())
		}
		select {
		case res := <-resultChan:
			t.Errorf("item should be retried, not returned to submitter; got result %v", res.Err)
		default:
		}
	})

	t.Run("generic error returns the item to its submitter", func(t *testing.T) {
		seq, resultChan := newSeqWithStagedItem(t)

		wantErr := errors.New("durable write failed")
		seq.EndSequencing(context.Background(), wantErr)

		if seq.txRetryQueue.Len() != 0 {
			t.Errorf("item should be returned to submitter, not re-queued; txRetryQueue len = %d", seq.txRetryQueue.Len())
		}
		select {
		case res := <-resultChan:
			if !errors.Is(res.Err, wantErr) {
				t.Errorf("submitter got %v, want %v", res.Err, wantErr)
			}
		default:
			t.Error("submitter never received a result")
		}
	})
}

func TestEndSequencingReturnsNonceTooLow(t *testing.T) {
	configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
	seq, err := NewSequencer(&ExecutionEngine{}, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	item, resultChan := makeTestQueueItem(t, 1, testBaseFee)
	tooLow := NonceError{sender: common.Address{1}, txNonce: 1, stateNonce: 3}
	seq.pendingQueueItemsResults = &pendingQueueItemsResults{
		hooks: &FullSequencingHooks{sequencedTxs: []sequencedTx{{queueItem: item, err: tooLow}}},
	}

	seq.EndSequencing(context.Background(), nil)

	select {
	case res := <-resultChan:
		if !errors.Is(res.Err, core.ErrNonceTooLow) {
			t.Errorf("nonce-too-low tx got %v, want ErrNonceTooLow", res.Err)
		}
	default:
		t.Error("nonce-too-low tx was never resolved")
	}
	if n := seq.txRetryQueue.Len(); n != 0 {
		t.Errorf("txRetryQueue.Len() = %d, want 0", n)
	}
}

func TestCheckHealthChosenSequencerDeadline(t *testing.T) {
	past := time.Now().Add(-time.Second)
	future := time.Now().Add(time.Hour)
	tests := []struct {
		name        string
		forwarder   *TxForwarder
		isActive    bool
		activeUntil *time.Time
		wantErr     error
	}{
		// Zero-value TxForwarder has enabled=false, so its CheckHealth returns
		// ErrNoSequencer.
		{"forwarding delegates to forwarder", &TxForwarder{}, false, &past, ErrNoSequencer},
		{"paused is healthy even past deadline", nil, false, &past, nil},
		{"active without coordinator signal is healthy", nil, true, nil, nil},
		{"active within deadline is healthy", nil, true, &future, nil},
		{"active past deadline is not chosen", nil, true, &past, ErrNotChosenSequencer},
		{"active after release is not chosen", nil, true, &time.Time{}, ErrNotChosenSequencer},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			engine := &ExecutionEngine{}
			configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
			seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			seq.forwarder = tt.forwarder
			seq.isActive = tt.isActive
			if tt.activeUntil != nil {
				seq.SetActiveUntil(*tt.activeUntil)
			}

			if got := seq.CheckHealth(context.Background()); !errors.Is(got, tt.wantErr) {
				t.Errorf("CheckHealth() = %v, want %v", got, tt.wantErr)
			}
		})
	}
}

// A block-creation turn that exits after the orderer is armed must leave the never-attempted
// txs in txRetryQueue via the deferred sweep, not fail them back to their submitters.
func TestCreateBlockRequeuesNeverAttemptedTxs(t *testing.T) {
	engine := newTestRecorderEngine(t, 0)
	configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
	// A non-nil l1Reader with no known L1 block forces the early exit after StartBlock.
	seq, err := NewSequencer(engine, &headerreader.HeaderReader{}, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	item, resultChan := makeTestQueueItem(t, 0, testBaseFee)
	ordererConfig := txOrdererConfig{
		latestHeader:         engine.bc.CurrentBlock(),
		baseFee:              big.NewInt(testBaseFee),
		maxBlockTxCandidates: math.MaxInt,
		maxBlockSpeed:        DefaultSequencerConfig.MaxBlockSpeed,
	}
	orderer := newFIFOTxOrderer(newStubOrdererSequencer(item), ordererConfig, DefaultFIFOConfig, DefaultSequencerConfig.PollInterval, 0)

	sequencedMsg, _ := seq.createBlockWithTxOrderer(context.Background(), orderer)

	if sequencedMsg != nil {
		t.Fatal("expected no block to be sequenced")
	}
	if seq.txRetryQueue.Len() != 1 {
		t.Fatalf("txRetryQueue.Len() = %d, want 1 (never-attempted tx re-queued)", seq.txRetryQueue.Len())
	}
	select {
	case res := <-resultChan:
		t.Errorf("never-attempted tx was resolved with %v; it should only be re-queued", res.Err)
	default:
	}
}

// panicAfterArmOrderer arms the block's candidates normally, then panics: it stands in for a
// panic anywhere in block creation while the orderer still holds txs.
type panicAfterArmOrderer struct{ *fifoTxOrderer }

func (p panicAfterArmOrderer) StartBlock() bool {
	p.fifoTxOrderer.StartBlock()
	panic("test-injected block creation panic")
}

// A panic during block creation must fail the orderer's remaining txs with an internal error
// rather than requeue them: a requeue could resurrect a tx that panics the sequencer in a loop.
func TestCreateBlockPanicFailsTxsInsteadOfRequeueing(t *testing.T) {
	engine := newTestRecorderEngine(t, 0)
	configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	item, resultChan := makeTestQueueItem(t, 0, testBaseFee)
	ordererConfig := txOrdererConfig{
		latestHeader:         engine.bc.CurrentBlock(),
		baseFee:              big.NewInt(testBaseFee),
		maxBlockTxCandidates: math.MaxInt,
		maxBlockSpeed:        DefaultSequencerConfig.MaxBlockSpeed,
	}
	orderer := newFIFOTxOrderer(newStubOrdererSequencer(item), ordererConfig, DefaultFIFOConfig, DefaultSequencerConfig.PollInterval, 0)

	sequencedMsg, throttle := seq.createBlockWithTxOrderer(context.Background(), panicAfterArmOrderer{orderer})

	if sequencedMsg != nil {
		t.Fatal("expected no block to be sequenced")
	}
	if throttle != DefaultSequencerConfig.MaxBlockSpeed {
		t.Errorf("throttle = %v, want MaxBlockSpeed %v", throttle, DefaultSequencerConfig.MaxBlockSpeed)
	}
	select {
	case res := <-resultChan:
		if !errors.Is(res.Err, sequencerInternalError) {
			t.Errorf("tx got %v, want sequencerInternalError", res.Err)
		}
	default:
		t.Error("tx from the panicked block was never resolved")
	}
	if seq.txRetryQueue.Len() != 0 {
		t.Errorf("txRetryQueue.Len() = %d, want 0 (failed txs must not be requeued)", seq.txRetryQueue.Len())
	}
}

// While inactive, backgroundForwarder is the only path that moves queued txs to the forwarder.
// With the forwarder temporarily disabled (ErrNoSequencer), the drained items must be re-queued
// for retry, not resolved or dropped.
func TestBackgroundForwarderDrainsQueuesWhileInactive(t *testing.T) {
	engine := &ExecutionEngine{}
	configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	seq.forwarder = &TxForwarder{}

	queued, queuedChan := makeTestQueueItem(t, 0, testBaseFee)
	seq.txQueue <- queued
	retried, retriedChan := makeTestQueueItem(t, 1, testBaseFee)
	seq.txRetryQueue.Push(retried)
	parked, parkedChan := makeTestQueueItem(t, 2, testBaseFee)
	seq.nonceFailures.cache.Add(
		addressAndNonce{nonce: 2},
		&nonceFailure{queueItem: parked, expiry: time.Now().Add(time.Hour)},
	)

	seq.backgroundForwarder(context.Background())

	if n := len(seq.txQueue); n != 0 {
		t.Errorf("len(txQueue) = %d, want 0", n)
	}
	if n := seq.nonceFailures.Len(); n != 0 {
		t.Errorf("nonceFailures.Len() = %d, want 0", n)
	}
	if n := seq.txRetryQueue.Len(); n != 3 {
		t.Errorf("txRetryQueue.Len() = %d, want 3", n)
	}
	for name, ch := range map[string]<-chan submissionResult{"queued": queuedChan, "retried": retriedChan, "parked": parkedChan} {
		select {
		case res := <-ch:
			t.Errorf("%s tx was resolved with %v; it should only be re-queued", name, res.Err)
		default:
		}
	}
}

func TestBackgroundForwarderExpiresNonceFailuresWhileInactive(t *testing.T) {
	engine := &ExecutionEngine{}
	configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	nonceErr := errors.New("nonce too high")
	resultChan := make(chan submissionResult, 2)
	seq.nonceFailures.cache.Add(
		addressAndNonce{nonce: 7},
		&nonceFailure{
			queueItem: txQueueItem{
				resultChan:     resultChan,
				returnedResult: &atomic.Bool{},
				ctx:            context.Background(),
			},
			nonceErr: nonceErr,
			expiry:   time.Now().Add(-time.Second),
		},
	)

	seq.backgroundForwarder(context.Background())

	select {
	case res := <-resultChan:
		if !errors.Is(res.Err, nonceErr) {
			t.Errorf("parked tx got %v, want the original nonce error", res.Err)
		}
	default:
		t.Error("expired nonce failure was not returned to the client")
	}
	if seq.nonceFailures.Len() != 0 {
		t.Errorf("nonceFailures.Len() = %d, want 0", seq.nonceFailures.Len())
	}
}

// failQueuedItems runs when the shutdown forwarder fails to initialize; it must resolve every
// queued item so submitters fail fast instead of waiting out their abort deadlines.
func TestFailQueuedItemsResolvesAllQueues(t *testing.T) {
	engine := &ExecutionEngine{}
	configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	pendingChan := make(chan submissionResult, 2)
	tx := types.NewTx(&types.DynamicFeeTx{Gas: 21000})
	seq.txQueue <- newRegularTxQueueItem(context.Background(), tx, arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtBlockPersisted}, pendingChan, false, 0)

	parkedChan := make(chan submissionResult, 2)
	seq.nonceFailures.cache.Add(
		addressAndNonce{nonce: 7},
		&nonceFailure{
			queueItem: txQueueItem{
				resultChan:     parkedChan,
				returnedResult: &atomic.Bool{},
				ctx:            context.Background(),
			},
		},
	)

	seq.failQueuedItems()

	for name, resultChan := range map[string]<-chan submissionResult{"pending tx": pendingChan, "parked nonce failure": parkedChan} {
		select {
		case res := <-resultChan:
			if !errors.Is(res.Err, ErrNoSequencer) {
				t.Errorf("%s got %v, want ErrNoSequencer", name, res.Err)
			}
		default:
			t.Errorf("%s was never resolved", name)
		}
	}
	if n := len(seq.txQueue); n != 0 {
		t.Errorf("len(txQueue) = %d, want 0", n)
	}
	if n := seq.nonceFailures.Len(); n != 0 {
		t.Errorf("nonceFailures.Len() = %d, want 0", n)
	}
}

// TestPausedSequencerTakesNoDelayedTurn fails loudly if the check regresses: the engine has no
// chain, so a delayed turn panics instead of returning.
func TestPausedSequencerTakesNoDelayedTurn(t *testing.T) {
	engine := &ExecutionEngine{}
	engine.delayedMsgs.Push(&delayedMsg{msgIdx: 7})
	configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if seq.IsActive() {
		t.Fatal("a freshly constructed sequencer should be paused")
	}

	sequencedMsg, wait := seq.StartSequencing(context.Background())
	if sequencedMsg != nil {
		t.Error("paused sequencer sequenced a delayed message")
	}
	if wait == 0 {
		t.Error("paused sequencer returned a zero wait, which hot-spins the sequencing loop")
	}
	if seq.execEngine.delayedMsgs.Len() != 1 {
		t.Error("delayed message should stay queued while paused")
	}
	if seq.sequencingState.lastTurn != noSequencingTurn {
		t.Errorf("lastTurn = %v, want noSequencingTurn", seq.sequencingState.lastTurn)
	}
}

// TestDelayedSequencingPanicThrottlesDelayedTurns drives a real panic through
// a delayed turn: the engine has no chain, so sequencing the head delayed
// message panics on the nil blockchain.
func TestDelayedSequencingPanicThrottlesDelayedTurns(t *testing.T) {
	ctx := context.Background()
	engine := &ExecutionEngine{}
	engine.delayedMsgs.Push(&delayedMsg{msgIdx: 7})
	configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	seq.Activate()

	before := time.Now()
	sequencedMsg, wait := seq.StartSequencing(ctx)
	after := time.Now()
	if sequencedMsg != nil {
		t.Error("panicking delayed turn produced a sequenced message")
	}
	if wait != 0 {
		t.Errorf("wait = %v, want 0 for a taken turn", wait)
	}
	if seq.pendingDelayedMsgCommit {
		t.Error("pendingDelayedMsgCommit set after a panicking delayed turn")
	}
	if seq.sequencingState.lastTurn != delayedSequencingTurn {
		t.Errorf("lastTurn = %v, want delayedSequencingTurn", seq.sequencingState.lastTurn)
	}
	throttledUntil := seq.sequencingState.delayedSequencingThrottledUntil
	if throttledUntil.Before(before.Add(delayedSequencingPanicThrottle)) || throttledUntil.After(after.Add(delayedSequencingPanicThrottle)) {
		t.Errorf("delayedSequencingThrottledUntil = %v, want within [%v, %v]", throttledUntil, before.Add(delayedSequencingPanicThrottle), after.Add(delayedSequencingPanicThrottle))
	}
	if !engine.createBlocksMutex.TryLock() {
		t.Fatal("createBlocksMutex still locked after the panic")
	}
	engine.createBlocksMutex.Unlock()
	if !engine.delayedMsgsMutex.TryLock() {
		t.Fatal("delayedMsgsMutex still locked after the panic")
	}
	engine.delayedMsgsMutex.Unlock()
	seq.EndSequencing(ctx, nil)
	if engine.delayedMsgs.Len() != 1 {
		t.Error("delayed message should stay queued after a panicking turn")
	}

	sequencedMsg, wait = seq.StartSequencing(ctx)
	if sequencedMsg != nil {
		t.Error("throttled delayed turn produced a sequenced message")
	}
	if wait <= DefaultSequencerConfig.MaxBlockSpeed {
		t.Errorf("wait = %v, want longer than MaxBlockSpeed %v while the delayed turn is throttled after a panic", wait, DefaultSequencerConfig.MaxBlockSpeed)
	}
	if seq.sequencingState.lastTurn != delayedSequencingTurn {
		t.Errorf("lastTurn = %v, want delayedSequencingTurn (no turn taken while throttled)", seq.sequencingState.lastTurn)
	}
	seq.EndSequencing(ctx, nil)
	if engine.delayedMsgs.Len() != 1 {
		t.Error("delayed message should stay queued while throttled")
	}
}

func TestSequencerDoesntBlockWithoutTransactions(t *testing.T) {
	engine := &ExecutionEngine{}
	configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	seq.Activate() // without this the paused sequencer returns before the turn decision

	done := make(chan time.Duration, 1)
	go func() {
		_, wait := seq.StartSequencing(context.Background())
		done <- wait
	}()

	select {
	case wait := <-done:
		if wait == 0 {
			t.Fatal("expected non-zero next sequence time")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StartSequencing blocked without transactions")
	}
}

func TestDeactivationResetsFilteredTxWaitMetric(t *testing.T) {
	for name, deactivate := range map[string]func(*Sequencer){
		"Pause": func(seq *Sequencer) { seq.Pause() },
		"ForwardTo": func(seq *Sequencer) {
			if err := seq.ForwardTo("http://127.0.0.1:1"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			engine := &ExecutionEngine{}
			configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
			seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			seq.StopWaiter.Start(context.Background(), seq)
			defer seq.StopWaiter.StopOnly()
			seq.Activate()
			haltFilteredTx(engine, []common.Hash{{1}})
			engine.delayedMsgsMutex.Lock()
			engine.waitingForFilteredTx.FirstSeen = time.Now().Add(-time.Minute)
			engine.delayedMsgsMutex.Unlock()
			engine.updateFilteredTxWaitMetric()
			if got := delayedSequencerFilteredTxWaitSeconds.Snapshot().Value(); got < 60 {
				t.Fatalf("while halted: filtered_tx_wait_seconds=%d, want at least 60", got)
			}
			deactivate(seq)
			if seq.IsActive() {
				t.Fatal("sequencer still active")
			}
			if got := delayedSequencerFilteredTxWaitSeconds.Snapshot().Value(); got != 0 {
				t.Fatalf("after %s: filtered_tx_wait_seconds=%d, want 0", name, got)
			}
		})
	}
}

func waitForQueuedTxCount(t *testing.T, seq *Sequencer, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for seq.QueuedTxCount() != want {
		if time.Now().After(deadline) {
			t.Fatalf("QueuedTxCount() = %d, want %d", seq.QueuedTxCount(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func assertPendingTxsLen(t *testing.T, seq *Sequencer, want int) {
	t.Helper()
	if got := seq.pendingTxs.len(); got != want {
		t.Fatalf("pendingTxs.len() = %d, want %d", got, want)
	}
}

func awaitResult(t *testing.T, resultChan chan error, label string) error {
	t.Helper()
	select {
	case res := <-resultChan:
		return res
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return", label)
		return nil
	}
}

func publishForCompletion(seq *Sequencer, ctx context.Context, tx *types.Transaction) error {
	_, err := seq.PublishTransaction(ctx, tx, arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtBlockPersisted})
	return err
}

func publishForReceipt(seq *Sequencer, ctx context.Context, tx *types.Transaction, timeout time.Duration) error {
	_, err := seq.PublishTransaction(ctx, tx, arbitrum_types.PublishTxnRequestParams{Timeout: timeout, WaitMode: arbitrum_types.ProvisionalReceiptAtExecution})
	return err
}

func assertSyncTimeout(t *testing.T, err error, tx *types.Transaction) {
	t.Helper()
	var coded rpc.Error
	var data rpc.DataError
	if !errors.As(err, &coded) || coded.ErrorCode() != txSyncTimeoutErrorCode || !errors.As(err, &data) || data.ErrorData() != tx.Hash().Hex() {
		t.Fatalf("expected the code %d sync timeout with data %s, got %v", txSyncTimeoutErrorCode, tx.Hash().Hex(), err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sync timeout %v does not unwrap to context.DeadlineExceeded", err)
	}
}

func TestPublishTransactionDedupsPendingNonces(t *testing.T) {
	ctx := context.Background()
	engine := newTestRecorderEngine(t, 0)
	config := DefaultSequencerConfig
	configFetcher := func() *SequencerConfig { return &config }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer := types.LatestSigner(engine.bc.Config())
	sign := func(tipCap, feeCap int64) *types.Transaction {
		return types.MustSignNewTx(key, signer, &types.DynamicFeeTx{
			ChainID:   engine.bc.Config().ChainID,
			Nonce:     0,
			GasTipCap: big.NewInt(tipCap),
			GasFeeCap: big.NewInt(feeCap),
			Gas:       21000,
		})
	}

	first := sign(10, 100)
	firstResult := make(chan error, 1)
	go func() { firstResult <- publishForCompletion(seq, ctx, first) }()
	waitForQueuedTxCount(t, seq, 1)

	if err := publishForCompletion(seq, ctx, first); !errors.Is(err, txpool.ErrAlreadyKnown) {
		t.Errorf("resubmitting the same tx = %v, want ErrAlreadyKnown", err)
	}
	bumped := sign(11, 110)
	seq.orderingStrategy.Store(orderingStrategyFIFO)
	if err := publishForCompletion(seq, ctx, bumped); !errors.Is(err, txpool.ErrReplaceUnderpriced) {
		t.Errorf("same nonce under FIFO = %v, want ErrNonceTooLow", err)
	}

	seq.orderingStrategy.Store(orderingStrategyPGA)
	if err := publishForCompletion(seq, ctx, sign(10, 109)); !errors.Is(err, txpool.ErrReplaceUnderpriced) {
		t.Errorf("same nonce without fee bump under PGA = %v, want ErrReplaceUnderpriced", err)
	}
	bumpedResult := make(chan error, 1)
	go func() { bumpedResult <- publishForCompletion(seq, ctx, bumped) }()
	waitForQueuedTxCount(t, seq, 2)
	if err := publishForCompletion(seq, ctx, bumped); !errors.Is(err, txpool.ErrAlreadyKnown) {
		t.Errorf("resubmitting the replacement = %v, want ErrAlreadyKnown", err)
	}
	assertPendingTxsLen(t, seq, 1)

	drain := func(want *types.Transaction) {
		t.Helper()
		item := <-seq.txQueue
		if item.tx.Hash() != want.Hash() {
			t.Fatalf("drained item is %s, want %s", item.tx.Hash(), want.Hash())
		}
		item.returnResult(nil)
	}
	drain(first)
	if res := awaitResult(t, firstResult, "first submission"); res != nil {
		t.Errorf("first submission = %v, want nil", res)
	}
	assertPendingTxsLen(t, seq, 1)
	if err := publishForCompletion(seq, ctx, bumped); !errors.Is(err, txpool.ErrAlreadyKnown) {
		t.Errorf("resubmitting the replacement after the replaced tx returned = %v, want ErrAlreadyKnown", err)
	}
	drain(bumped)
	if res := awaitResult(t, bumpedResult, "replacement submission"); res != nil {
		t.Errorf("replacement submission = %v, want nil", res)
	}
	assertPendingTxsLen(t, seq, 0)
}

func TestPublishTransactionRejectsWhenQueueFull(t *testing.T) {
	ctx := context.Background()
	engine := newTestRecorderEngine(t, 0)
	config := DefaultSequencerConfig
	config.QueueSize = 1
	configFetcher := func() *SequencerConfig { return &config }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	signer := types.LatestSigner(engine.bc.Config())
	newTx := func() *types.Transaction {
		key, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		return types.MustSignNewTx(key, signer, &types.DynamicFeeTx{
			ChainID:   engine.bc.Config().ChainID,
			Nonce:     0,
			GasTipCap: big.NewInt(10),
			GasFeeCap: big.NewInt(100),
			Gas:       21000,
		})
	}

	first := newTx()
	firstResult := make(chan error, 1)
	go func() { firstResult <- publishForCompletion(seq, ctx, first) }()
	waitForQueuedTxCount(t, seq, 1)

	start := time.Now()
	if err := publishForCompletion(seq, ctx, newTx()); !errors.Is(err, ErrQueueFull) {
		t.Errorf("publishing into a full queue = %v, want ErrQueueFull", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("rejection took %v, want an immediate return", elapsed)
	}
	if n := seq.pendingTxs.len(); n != 1 {
		t.Errorf("pendingTxs.len() = %d, want 1 after the rejected tx released its nonce", n)
	}

	drain := func(want *types.Transaction) {
		t.Helper()
		item := <-seq.txQueue
		if item.tx.Hash() != want.Hash() {
			t.Fatalf("drained item is %s, want %s", item.tx.Hash(), want.Hash())
		}
		item.returnResult(nil)
	}
	drain(first)
	if res := awaitResult(t, firstResult, "first submission"); res != nil {
		t.Errorf("first submission = %v, want nil", res)
	}

	third := newTx()
	thirdResult := make(chan error, 1)
	go func() { thirdResult <- publishForCompletion(seq, ctx, third) }()
	waitForQueuedTxCount(t, seq, 1)
	drain(third)
	if res := awaitResult(t, thirdResult, "submission after the queue drained"); res != nil {
		t.Errorf("submission after the queue drained = %v, want nil", res)
	}
}

func TestPublishTransactionWithoutRejectNoopReplacements(t *testing.T) {
	ctx := context.Background()
	engine := newTestRecorderEngine(t, 0)
	config := DefaultSequencerConfig
	config.RejectNoopReplacements = false
	configFetcher := func() *SequencerConfig { return &config }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	tx := types.MustSignNewTx(key, types.LatestSigner(engine.bc.Config()), &types.DynamicFeeTx{
		ChainID:   engine.bc.Config().ChainID,
		Nonce:     0,
		GasTipCap: big.NewInt(10),
		GasFeeCap: big.NewInt(100),
		Gas:       21000,
	})

	results := make(chan error, 2)
	for range 2 {
		go func() { results <- publishForCompletion(seq, ctx, tx) }()
	}
	waitForQueuedTxCount(t, seq, 2)
	assertPendingTxsLen(t, seq, 0)
	for range 2 {
		item := <-seq.txQueue
		item.returnResult(nil)
	}
	for range 2 {
		if res := awaitResult(t, results, "submission"); res != nil {
			t.Errorf("submission = %v, want nil", res)
		}
	}

	syncResult := make(chan error, 1)
	go func() { syncResult <- publishForReceipt(seq, ctx, tx, 10*time.Second) }()
	plainResult := make(chan error, 1)
	go func() { plainResult <- publishForCompletion(seq, ctx, tx) }()
	waitForQueuedTxCount(t, seq, 2)
	for range 2 {
		item := <-seq.txQueue
		item.returnResult(context.DeadlineExceeded)
	}
	for _, submission := range []struct {
		label  string
		result chan error
	}{{"sync submission", syncResult}, {"plain submission", plainResult}} {
		if res := awaitResult(t, submission.result, submission.label); res != context.DeadlineExceeded { //nolint:errorlint // the bare deadline, not one wrapped in a coded answer
			t.Errorf("%s = %v, want the bare context.DeadlineExceeded", submission.label, res)
		}
	}
}

type SequencerConfigBuilder struct {
	config SequencerConfig
}

func newSequencerConfigBuilder() *SequencerConfigBuilder {
	return &SequencerConfigBuilder{
		config: DefaultSequencerConfig,
	}
}

func (b *SequencerConfigBuilder) WithQueueTimeout(timeout time.Duration) *SequencerConfigBuilder {
	b.config.QueueTimeout = timeout
	return b
}

func (b *SequencerConfigBuilder) WithQueueSize(size int) *SequencerConfigBuilder {
	b.config.QueueSize = size
	return b
}

func (b *SequencerConfigBuilder) WithTimeboostExpressLaneAdvantage(advantage time.Duration) *SequencerConfigBuilder {
	b.config.Timeboost.ExpressLaneAdvantage = advantage
	return b
}

func (b *SequencerConfigBuilder) Build() SequencerConfig {
	return b.config
}

type SeqTest struct {
	engine     *ExecutionEngine
	seq        *Sequencer
	takenItems []txQueueItem
}

func newSeqTest(t *testing.T, configBuilder *SequencerConfigBuilder) *SeqTest {
	t.Helper()
	engine := newTestRecorderEngine(t, 0)
	configFetcher := func() *SequencerConfig { cfg := configBuilder.Build(); return &cfg }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &SeqTest{
		engine: engine,
		seq:    seq,
	}
	// Runs even after a failed assertion, so every waiter goroutine exits inside the synctest bubble
	// instead of leaving it deadlocked.
	t.Cleanup(f.returnLiveItems)
	return f
}

// Use instead of reading f.seq.txQueue, so cleanup can return the item if the test does not.
func (f *SeqTest) takeItem() txQueueItem {
	item := <-f.seq.txQueue
	f.takenItems = append(f.takenItems, item)
	return item
}

func (f *SeqTest) returnLiveItems() {
	for len(f.seq.txQueue) > 0 {
		f.takenItems = append(f.takenItems, <-f.seq.txQueue)
	}
	for _, item := range f.takenItems {
		item.returnResult(nil)
	}
	synctest.Wait()
}

func (f *SeqTest) PublishTransaction(tx *types.Transaction, params arbitrum_types.PublishTxnRequestParams) (answers <-chan error, hangUp context.CancelFunc) {
	callerCtx, hangUp := context.WithCancel(context.Background())
	answersChan := make(chan error, 1)
	go func() {
		_, err := f.seq.PublishTransaction(callerCtx, tx, params)
		answersChan <- err
	}()
	return answersChan, hangUp
}

func (f *SeqTest) assertHeld(t *testing.T, sender common.Address, tx *types.Transaction, want bool) {
	t.Helper()
	if got := f.seq.pendingTxs.held(sender, tx.Nonce()); got != want {
		t.Fatalf("nonce held = %v, want %v", got, want)
	}
}

// Call after synctest.Wait: it fails at once instead of waiting for the caller.
func (f *SeqTest) callerReturned(t *testing.T, answers <-chan error) error {
	t.Helper()
	select {
	case err := <-answers:
		return err
	default:
		t.Fatal("caller is still waiting")
		return nil
	}
}

// newTx signs with a fresh key so each tx has its own sender and passes the nonce admission check.
func (f *SeqTest) newTx(t *testing.T) (*types.Transaction, common.Address) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	tx := types.MustSignNewTx(key, types.LatestSigner(f.engine.bc.Config()), &types.DynamicFeeTx{
		ChainID:   f.engine.bc.Config().ChainID,
		Nonce:     0,
		GasTipCap: big.NewInt(10),
		GasFeeCap: big.NewInt(100),
		Gas:       21000,
	})
	return tx, crypto.PubkeyToAddress(key.PublicKey)
}

func assertPublishError(err error) func(t *testing.T, gotErr error, _ *types.Transaction) {
	return func(t *testing.T, gotErr error, _ *types.Transaction) {
		t.Helper()
		if !errors.Is(gotErr, err) {
			t.Fatalf("expected error %v, got %v", err, gotErr)
		}
	}
}
func assertError(err error) func(t *testing.T, gotErr error) {
	return func(t *testing.T, gotErr error) {
		t.Helper()
		if !errors.Is(gotErr, err) {
			t.Fatalf("expected error %v, got %v", err, gotErr)
		}
	}
}

func answerWith(result submissionResult) func(cancelRequestCtx context.CancelFunc, item *txQueueItem) {
	return func(cancelRequestCtx context.CancelFunc, item *txQueueItem) {
		item.answer(result)
	}
}

func cancelRequest() func(cancelRequestCtx context.CancelFunc, item *txQueueItem) {
	return func(cancelRequestCtx context.CancelFunc, item *txQueueItem) {
		cancelRequestCtx()
	}
}

// Unlike answerWith, returnWith is the item's terminal signal: it sends err and closes the channel.
func returnWith(err error) func(cancelRequestCtx context.CancelFunc, item *txQueueItem) {
	return func(cancelRequestCtx context.CancelFunc, item *txQueueItem) {
		item.returnResult(err)
	}
}

// timeOnly does nothing: reaching the step's time is the event, such as the item's deadline.
func timeOnly() func(cancelRequestCtx context.CancelFunc, item *txQueueItem) {
	return func(cancelRequestCtx context.CancelFunc, item *txQueueItem) {}
}

func passTime(d time.Duration) func(cancelRequestCtx context.CancelFunc, item *txQueueItem) {
	return func(cancelRequestCtx context.CancelFunc, item *txQueueItem) {
		synctest.Sleep(d)
	}
}

func closeChannel() func(cancelRequestCtx context.CancelFunc, item *txQueueItem) {
	return func(cancelRequestCtx context.CancelFunc, item *txQueueItem) {
		// Marked returned so cleanup does not close the channel again.
		item.returnedResult.Store(true)
		close(item.resultChan)
	}
}

// A sync submitter whose own wait ends first gets the EIP-7966 code 4 answer. One still waiting
// when the queue drops the tx gets the bare deadline, as a plain submitter does: the tx is gone.
func TestPublishTransactionSync_AnswersEachTimeout(t *testing.T) {
	var validReceipt = arbitrum_types.TxReceipt{}
	var customError = errors.New("custom error")
	for _, tc := range []struct {
		name                             string
		requestTimeout                   time.Duration
		queueTimeout                     time.Duration
		elAdvantage                      time.Duration
		reactAt                          time.Duration
		reactWith                        func(cancelRequestCtx context.CancelFunc, item *txQueueItem)
		assertPublishErr                 func(t *testing.T, err error, tx *types.Transaction)
		assertQueueItemErrBeforeReaction func(t *testing.T, err error)
		assertQueueItemErrAfterReaction  func(t *testing.T, err error)
	}{
		// demonstrates we handle the answer correctly
		{
			name:                             "channel is closed",
			queueTimeout:                     5 * time.Second,
			reactWith:                        closeChannel(),
			assertPublishErr:                 assertPublishError(sequencerInternalError),
			assertQueueItemErrBeforeReaction: assertError(nil),              // => queue should not expire yet
			assertQueueItemErrAfterReaction:  assertError(context.Canceled), // => the returned item's ctx is cleaned up
		},
		{
			name:                             "immediate answer missing receipt",
			queueTimeout:                     5 * time.Second,
			reactWith:                        answerWith(submissionResult{}),
			assertPublishErr:                 assertPublishError(sequencerInternalError),
			assertQueueItemErrBeforeReaction: assertError(nil),              // => queue should not expire yet
			assertQueueItemErrAfterReaction:  assertError(context.Canceled), // => the returned item's ctx is cleaned up
		},
		// demonstrates we configure the timeout correctly
		{
			name:                             "immediate answer",
			queueTimeout:                     5 * time.Second,
			reactWith:                        answerWith(submissionResult{Receipt: validReceipt}),
			assertPublishErr:                 assertPublishError(nil),
			assertQueueItemErrBeforeReaction: assertError(nil),              // => queue should not expire yet
			assertQueueItemErrAfterReaction:  assertError(context.Canceled), // => the returned item's ctx is cleaned up
		},
		{
			name:                             "late answer",
			queueTimeout:                     5 * time.Second,
			reactAt:                          5*time.Second - 1*time.Microsecond,
			reactWith:                        answerWith(submissionResult{Receipt: validReceipt}),
			assertPublishErr:                 assertPublishError(nil),
			assertQueueItemErrBeforeReaction: assertError(nil),              // => queue should not expire yet
			assertQueueItemErrAfterReaction:  assertError(context.Canceled), // => the returned item's ctx is cleaned up
		},
		{
			name:                             "queue item expires",
			queueTimeout:                     5 * time.Second,
			reactAt:                          5 * time.Second,
			reactWith:                        answerWith(submissionResult{Err: context.DeadlineExceeded}),
			assertPublishErr:                 assertPublishError(context.DeadlineExceeded),
			assertQueueItemErrBeforeReaction: assertError(context.DeadlineExceeded), // => queue item should be expired
		},
		{
			name:                             "late answer with timeboost",
			queueTimeout:                     5 * time.Second,
			elAdvantage:                      1 * time.Second,
			reactAt:                          6*time.Second - 1*time.Microsecond,
			reactWith:                        answerWith(submissionResult{Receipt: validReceipt}),
			assertPublishErr:                 assertPublishError(nil),
			assertQueueItemErrBeforeReaction: assertError(nil),
			assertQueueItemErrAfterReaction:  assertError(context.Canceled), // => the returned item's ctx is cleaned up
		}, {
			name:                             "queue item expires with timeboost",
			queueTimeout:                     5 * time.Second,
			elAdvantage:                      1 * time.Second,
			reactAt:                          6 * time.Second,
			reactWith:                        answerWith(submissionResult{Err: context.DeadlineExceeded}),
			assertPublishErr:                 assertPublishError(context.DeadlineExceeded),
			assertQueueItemErrBeforeReaction: assertError(context.DeadlineExceeded),
		},
		// demonstrates we have give up at some point if there is no answer in time
		{
			name:                             "no answer from sequencer",
			queueTimeout:                     10 * time.Second,
			assertPublishErr:                 assertPublishError(context.DeadlineExceeded),
			assertQueueItemErrBeforeReaction: assertError(context.DeadlineExceeded),
		},
		// demonstrates behavior when request timeout interacts with queue timeout
		{
			name:                             "request timeout ends first",
			requestTimeout:                   2 * time.Second,
			queueTimeout:                     5 * time.Second,
			reactAt:                          2 * time.Second,
			reactWith:                        answerWith(submissionResult{Err: customError}), // the result should be ignored as it's too late
			assertPublishErr:                 assertSyncTimeout,
			assertQueueItemErrBeforeReaction: assertError(nil), // => queue item should not expire despite request handler ending
		},
		{
			name:                             "request timeout exceeds queue timeout",
			requestTimeout:                   7 * time.Second,
			queueTimeout:                     5 * time.Second,
			reactAt:                          5 * time.Second,
			reactWith:                        answerWith(submissionResult{Err: customError}),
			assertPublishErr:                 assertPublishError(customError),
			assertQueueItemErrBeforeReaction: assertError(context.DeadlineExceeded), // => queue item expired
		},
		// demostrates request hang-up does not affect the queue item expiration
		{
			name:                             "request hang-up does not affect queue item expiration or handler lifetime",
			queueTimeout:                     5 * time.Second,
			reactAt:                          2 * time.Second,
			reactWith:                        cancelRequest(),
			assertPublishErr:                 assertPublishError(context.Canceled),
			assertQueueItemErrBeforeReaction: assertError(nil), // => queue item should not expire despite request handler ending
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSeqTest(t, newSequencerConfigBuilder().WithQueueTimeout(tc.queueTimeout).WithTimeboostExpressLaneAdvantage(tc.elAdvantage))
				tx, _ := f.newTx(t)

				answers, cancelRequest := f.PublishTransaction(tx, arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.ProvisionalReceiptAtExecution, Timeout: tc.requestTimeout})

				item := f.takeItem()
				if tc.reactWith != nil {
					synctest.Sleep(tc.reactAt) // ensures all go routines have reacted to time changes
					tc.assertQueueItemErrBeforeReaction(t, item.ctx.Err())
					tc.reactWith(cancelRequest, &item)
					synctest.Wait() // ensures request handler reacts to the action
					// ensure the queue item error is checked after reacting
					if tc.assertQueueItemErrAfterReaction != nil {
						tc.assertQueueItemErrAfterReaction(t, item.ctx.Err())
					} else {
						tc.assertQueueItemErrBeforeReaction(t, item.ctx.Err()) // => queue item should not be affected
					}
				}

				err := <-answers
				tc.assertPublishErr(t, err, tx)
			})
		})
	}
}

// A queue error is the tx's final result, whatever the wait mode: nothing was queued.
func TestPublishTransactionQueueErrorFreesNonce(t *testing.T) {
	for _, mode := range []arbitrum_types.TxWaitMode{
		arbitrum_types.NoReceiptAtBlockPersisted,
		arbitrum_types.ProvisionalReceiptAtExecution,
		arbitrum_types.NoReceiptAtAdmission,
	} {
		t.Run(mode.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSeqTest(t, newSequencerConfigBuilder().WithQueueTimeout(5*time.Second).WithQueueSize(1))
				filler, fillerSender := f.newTx(t)
				_, err := f.seq.PublishTransaction(context.Background(), filler, arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtAdmission})
				require.NoError(t, err)

				tx, sender := f.newTx(t)
				_, err = f.seq.PublishTransaction(context.Background(), tx, arbitrum_types.PublishTxnRequestParams{WaitMode: mode})
				require.ErrorIs(t, err, ErrQueueFull)
				f.assertHeld(t, fillerSender, filler, true)
				f.assertHeld(t, sender, tx, false)
			})
		})
	}
}

// A sync caller still waiting frees the nonce with the first result it gets, an execution answer
// included.
func TestPublishTransactionSync_FreesNonceWithResult(t *testing.T) {
	const queueTimeout = 5 * time.Second
	var validReceipt = arbitrum_types.TxReceipt{}
	var customError = errors.New("custom error")
	blockPersisted := arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtBlockPersisted}
	provisionalReceipt := arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.ProvisionalReceiptAtExecution}
	for _, tc := range []struct {
		name             string
		requestParams    arbitrum_types.PublishTxnRequestParams
		reactAt          time.Duration
		reactWith        func(cancelRequestCtx context.CancelFunc, item *txQueueItem)
		assertPublishErr func(t *testing.T, err error, tx *types.Transaction)
	}{
		{
			name:             "item returns",
			requestParams:    blockPersisted,
			reactWith:        returnWith(nil),
			assertPublishErr: assertPublishError(nil),
		},
		{
			name:             "item returns an error",
			requestParams:    blockPersisted,
			reactWith:        returnWith(customError),
			assertPublishErr: assertPublishError(customError),
		},
		{
			name:             "item returns an error",
			requestParams:    provisionalReceipt,
			reactWith:        returnWith(customError),
			assertPublishErr: assertPublishError(customError),
		},
		{
			name:             "item closes the channel without a result",
			requestParams:    blockPersisted,
			reactWith:        closeChannel(),
			assertPublishErr: assertPublishError(sequencerInternalError),
		},
		{
			name:             "item closes the channel without a result",
			requestParams:    provisionalReceipt,
			reactWith:        closeChannel(),
			assertPublishErr: assertPublishError(sequencerInternalError),
		},
		{
			name:             "item answers with a receipt",
			requestParams:    provisionalReceipt,
			reactWith:        answerWith(submissionResult{Receipt: validReceipt}),
			assertPublishErr: assertPublishError(nil),
		},
		{
			name:             "item answers with an error",
			requestParams:    provisionalReceipt,
			reactWith:        answerWith(submissionResult{Err: customError}),
			assertPublishErr: assertPublishError(customError),
		},
		// The item's deadline passed long before, but the caller holds the nonce until its own
		// abort deadline.
		{
			name:             "item times out, caller gives up at its abort deadline",
			requestParams:    blockPersisted,
			reactAt:          2*queueTimeout - time.Nanosecond,
			reactWith:        passTime(time.Nanosecond),
			assertPublishErr: assertPublishError(context.DeadlineExceeded),
		},
		{
			name:             "item times out, caller gives up at its abort deadline",
			requestParams:    provisionalReceipt,
			reactAt:          2*queueTimeout - time.Nanosecond,
			reactWith:        passTime(time.Nanosecond),
			assertPublishErr: assertPublishError(context.DeadlineExceeded),
		},
	} {
		t.Run(tc.requestParams.WaitMode.String()+"/"+tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSeqTest(t, newSequencerConfigBuilder().WithQueueTimeout(queueTimeout))
				tx, sender := f.newTx(t)
				answers, hangUp := f.PublishTransaction(tx, tc.requestParams)
				item := f.takeItem()

				synctest.Sleep(tc.reactAt)
				f.assertHeld(t, sender, tx, true)
				tc.reactWith(hangUp, &item)
				synctest.Wait()
				f.assertHeld(t, sender, tx, false)
				tc.assertPublishErr(t, f.callerReturned(t, answers), tx)
			})
		})
	}
}

// When a sync caller returns before its result, the nonce stays held, even through a later
// execution answer, until the item closes its channel or times out.
func TestPublishTransactionSync_HoldsNonceAfterEarlyReturn(t *testing.T) {
	const queueTimeout = 5 * time.Second
	const elAdvantage = time.Second
	const requestTimeout = 2 * time.Second
	var validReceipt = arbitrum_types.TxReceipt{}
	blockPersisted := arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtBlockPersisted}
	provisionalReceipt := arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.ProvisionalReceiptAtExecution}
	provisionalReceiptWithTimeout := arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.ProvisionalReceiptAtExecution, Timeout: requestTimeout}
	// All *At fields count from submission.
	for _, tc := range []struct {
		name             string
		requestParams    arbitrum_types.PublishTxnRequestParams
		elAdvantage      time.Duration
		reactAt          time.Duration
		reactWith        func(cancelRequestCtx context.CancelFunc, item *txQueueItem)
		assertPublishErr func(t *testing.T, err error, tx *types.Transaction)
		answerWith       func(cancelRequestCtx context.CancelFunc, item *txQueueItem)
		answerAt         time.Duration
		endWith          func(cancelRequestCtx context.CancelFunc, item *txQueueItem)
		endAt            time.Duration
	}{
		{
			name:             "hang-up, item closes the channel",
			requestParams:    blockPersisted,
			reactAt:          time.Second,
			reactWith:        cancelRequest(),
			assertPublishErr: assertPublishError(context.Canceled),
			endAt:            3 * time.Second,
			endWith:          returnWith(nil),
		},
		{
			name:             "hang-up, item closes the channel",
			requestParams:    provisionalReceipt,
			reactAt:          time.Second,
			reactWith:        cancelRequest(),
			assertPublishErr: assertPublishError(context.Canceled),
			endAt:            3 * time.Second,
			endWith:          returnWith(nil),
		},
		{
			name:             "hang-up, item times out",
			requestParams:    blockPersisted,
			elAdvantage:      elAdvantage,
			reactAt:          time.Second,
			reactWith:        cancelRequest(),
			assertPublishErr: assertPublishError(context.Canceled),
			endAt:            queueTimeout + elAdvantage, // item deadline
			endWith:          timeOnly(),
		},
		{
			name:             "hang-up, item times out",
			requestParams:    provisionalReceipt,
			elAdvantage:      elAdvantage,
			reactAt:          time.Second,
			reactWith:        cancelRequest(),
			assertPublishErr: assertPublishError(context.Canceled),
			endAt:            queueTimeout + elAdvantage, // item deadline
			endWith:          timeOnly(),
		},
		{
			name:             "hang-up, item answers, then closes the channel",
			requestParams:    provisionalReceipt,
			reactAt:          time.Second,
			reactWith:        cancelRequest(),
			assertPublishErr: assertPublishError(context.Canceled),
			answerAt:         2 * time.Second,
			answerWith:       answerWith(submissionResult{Receipt: validReceipt}),
			endAt:            3 * time.Second,
			endWith:          returnWith(nil),
		},
		{
			name:             "hang-up, item answers, then times out",
			requestParams:    provisionalReceipt,
			elAdvantage:      elAdvantage,
			reactAt:          time.Second,
			reactWith:        cancelRequest(),
			assertPublishErr: assertPublishError(context.Canceled),
			answerAt:         2 * time.Second,
			answerWith:       answerWith(submissionResult{Receipt: validReceipt}),
			endAt:            queueTimeout + elAdvantage, // item deadline
			endWith:          timeOnly(),
		},
		{
			name:             "request timeout, item closes the channel",
			requestParams:    provisionalReceiptWithTimeout,
			reactAt:          requestTimeout,
			reactWith:        timeOnly(),
			assertPublishErr: assertSyncTimeout,
			endAt:            4 * time.Second,
			endWith:          returnWith(nil),
		},
		{
			name:             "request timeout, item times out",
			requestParams:    provisionalReceiptWithTimeout,
			elAdvantage:      elAdvantage,
			reactAt:          requestTimeout,
			reactWith:        timeOnly(),
			assertPublishErr: assertSyncTimeout,
			endAt:            queueTimeout + elAdvantage, // item deadline
			endWith:          timeOnly(),
		},
		{
			name:             "request timeout, item answers, then closes the channel",
			requestParams:    provisionalReceiptWithTimeout,
			reactAt:          requestTimeout,
			reactWith:        timeOnly(),
			assertPublishErr: assertSyncTimeout,
			answerAt:         3 * time.Second,
			answerWith:       answerWith(submissionResult{Receipt: validReceipt}),
			endAt:            4 * time.Second,
			endWith:          returnWith(nil),
		},
		{
			name:             "request timeout, item answers, then times out",
			requestParams:    provisionalReceiptWithTimeout,
			elAdvantage:      elAdvantage,
			reactAt:          requestTimeout,
			reactWith:        timeOnly(),
			assertPublishErr: assertSyncTimeout,
			answerAt:         3 * time.Second,
			answerWith:       answerWith(submissionResult{Receipt: validReceipt}),
			endAt:            queueTimeout + elAdvantage, // item deadline
			endWith:          timeOnly(),
		},
	} {
		t.Run(tc.requestParams.WaitMode.String()+"/"+tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSeqTest(t, newSequencerConfigBuilder().WithQueueTimeout(queueTimeout).WithTimeboostExpressLaneAdvantage(tc.elAdvantage))
				tx, sender := f.newTx(t)
				start := time.Now()
				answers, hangUp := f.PublishTransaction(tx, tc.requestParams)
				item := f.takeItem()

				synctest.Sleep(time.Until(start.Add(tc.reactAt)))
				tc.reactWith(hangUp, &item)
				synctest.Wait()
				tc.assertPublishErr(t, f.callerReturned(t, answers), tx)
				f.assertHeld(t, sender, tx, true)

				if tc.answerWith != nil {
					synctest.Sleep(time.Until(start.Add(tc.answerAt)))
					tc.answerWith(hangUp, &item)
					synctest.Wait()
					f.assertHeld(t, sender, tx, true)
				}

				synctest.Sleep(time.Until(start.Add(tc.endAt)) - time.Nanosecond)
				f.assertHeld(t, sender, tx, true)
				synctest.Sleep(time.Nanosecond)
				tc.endWith(hangUp, &item)
				synctest.Wait()
				f.assertHeld(t, sender, tx, false)
			})
		})
	}
}

// An async caller returns at admission, so the nonce stays held until the item closes its channel
// or times out.
func TestPublishTransactionAsync_HoldsNonceUntilItemEnds(t *testing.T) {
	const queueTimeout = 5 * time.Second
	const elAdvantage = time.Second
	// All *At fields count from submission.
	for _, tc := range []struct {
		name        string
		elAdvantage time.Duration
		endWith     func(cancelRequestCtx context.CancelFunc, item *txQueueItem)
		endAt       time.Duration
	}{
		{
			name:    "item closes the channel",
			endAt:   time.Second,
			endWith: returnWith(nil),
		},
		{
			name:    "item times out",
			endAt:   queueTimeout, // item deadline
			endWith: timeOnly(),
		},
		{
			name:        "item times out with timeboost",
			elAdvantage: elAdvantage,
			endAt:       queueTimeout + elAdvantage, // item deadline
			endWith:     timeOnly(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSeqTest(t, newSequencerConfigBuilder().WithQueueTimeout(queueTimeout).WithTimeboostExpressLaneAdvantage(tc.elAdvantage))
				tx, sender := f.newTx(t)
				start := time.Now()
				answers, hangUp := f.PublishTransaction(tx, arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtAdmission})
				item := f.takeItem()
				synctest.Wait()
				require.NoError(t, f.callerReturned(t, answers))

				synctest.Sleep(time.Until(start.Add(tc.endAt)) - time.Nanosecond)
				f.assertHeld(t, sender, tx, true)
				synctest.Sleep(time.Nanosecond)
				tc.endWith(hangUp, &item)
				synctest.Wait()
				f.assertHeld(t, sender, tx, false)
			})
		})
	}
}

func TestPublishTransaction_NoReceiptAtAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSeqTest(t, newSequencerConfigBuilder().WithQueueTimeout(5*time.Second))
		params := arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtAdmission}

		tx, _ := f.newTx(t)
		_, err := f.seq.PublishTransaction(context.Background(), tx, params)
		// on error it would timeout immediately under fake time because it's a synctest

		require.NoError(t, err)
		item := f.takeItem()
		require.Equal(t, tx.Hash(), item.tx.Hash())
		require.NoError(t, item.ctx.Err()) // queue item is still alive despite PublishTransaction exit
	})
}

func TestPublishTransaction_NoReceiptAtAdmission_QueueFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSeqTest(t, newSequencerConfigBuilder().WithQueueTimeout(5*time.Second).WithQueueSize(1))
		params := arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtAdmission}
		tx1, _ := f.newTx(t)
		tx2, _ := f.newTx(t)
		require.NotEqual(t, tx1.Hash(), tx2.Hash())

		// The sequencer loop is not started, so nothing drains the single slot.
		_, err := f.seq.PublishTransaction(context.Background(), tx1, params)
		require.NoError(t, err)

		_, err = f.seq.PublishTransaction(context.Background(), tx2, params)
		// on error it would timeout immediately under fake time because it's a synctest

		require.EqualError(t, err, ErrQueueFull.Error())
		require.Len(t, f.seq.txQueue, 1)
		require.Equal(t, tx1.Hash(), f.takeItem().tx.Hash())
	})
}

func TestPauseReturnsBeforeEndSequencing(t *testing.T) {
	engine := &ExecutionEngine{}
	configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
	seq, err := NewSequencer(engine, nil, configFetcher, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	seq.Activate()
	// StartSequencing leaves a regular turn's results here until EndSequencing.
	seq.pendingQueueItemsResults = &pendingQueueItemsResults{hooks: &FullSequencingHooks{}}

	paused := make(chan struct{})
	go func() {
		seq.Pause()
		close(paused)
	}()
	select {
	case <-paused:
	case <-time.After(5 * time.Second):
		t.Fatal("Pause waited for EndSequencing")
	}
	if seq.QuiescentForTesting() {
		t.Fatal("quiescent while a turn awaits EndSequencing")
	}
	seq.EndSequencing(context.Background(), nil)
	if !seq.QuiescentForTesting() {
		t.Fatal("not quiescent after EndSequencing")
	}
}

func TestQuiescentForTesting(t *testing.T) {
	for name, tt := range map[string]struct {
		stage     func(*Sequencer, txQueueItem)
		quiescent bool
		pending   int
	}{
		"idle":                  {func(*Sequencer, txQueueItem) {}, true, 0},
		"queued tx":             {func(s *Sequencer, item txQueueItem) { s.txQueue <- item }, false, 1},
		"retry queue":           {func(s *Sequencer, item txQueueItem) { s.txRetryQueue.Push(item) }, false, 1},
		"auction resolution tx": {func(s *Sequencer, item txQueueItem) { s.timeboostAuctionResolutionTxQueue <- item }, false, 1},
		"staged delayed commit": {func(s *Sequencer, _ txQueueItem) { s.pendingDelayedMsgCommit = true }, false, 0},
		"forwarding pass":       {func(s *Sequencer, _ txQueueItem) { s.forwardingPass.Store(true) }, false, 0},
		"parked nonce failure": {func(s *Sequencer, item txQueueItem) {
			s.nonceFailures.Add(NonceError{txNonce: 1}, item)
		}, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			configFetcher := func() *SequencerConfig { c := DefaultSequencerConfig; return &c }
			seq, err := NewSequencer(&ExecutionEngine{}, nil, configFetcher, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			item, _ := makeTestQueueItem(t, 1, testBaseFee)
			tt.stage(seq, item)
			if got := seq.QuiescentForTesting(); got != tt.quiescent {
				t.Errorf("QuiescentForTesting() = %v, want %v", got, tt.quiescent)
			}
			if got := seq.PendingRegularTxCountForTesting(); got != tt.pending {
				t.Errorf("PendingRegularTxCountForTesting() = %d, want %d", got, tt.pending)
			}
		})
	}
}
