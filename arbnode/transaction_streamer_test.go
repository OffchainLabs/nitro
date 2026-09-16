// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbnode

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/offchainlabs/nitro/arbnode/db/schema"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/execution"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

type blockingHeadExecutionClient struct {
	execution.ExecutionClient
	headRequestStarted chan struct{}
	headRequestStopped chan struct{}
	headRequestRelease chan struct{}
	startedOnce        sync.Once
	stoppedOnce        sync.Once
	releaseOnce        sync.Once
}

func (c *blockingHeadExecutionClient) HeadMessageIndex() containers.PromiseInterface[arbutil.MessageIndex] {
	return containers.DoPromise(context.Background(), func(ctx context.Context) (arbutil.MessageIndex, error) {
		c.startedOnce.Do(func() { close(c.headRequestStarted) })
		defer c.stoppedOnce.Do(func() { close(c.headRequestStopped) })
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-c.headRequestRelease:
			return 0, errors.New("blocking head request released by test")
		}
	})
}

func (c *blockingHeadExecutionClient) releaseHeadRequest() {
	c.releaseOnce.Do(func() { close(c.headRequestRelease) })
}

const processedMessageCountTestTimeout = 5 * time.Second

func waitForProcessedMessageCountSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(processedMessageCountTestTimeout):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func TestGetProcessedMessageCountReturnsWhenCallerStops(t *testing.T) {
	execClient := &blockingHeadExecutionClient{
		headRequestStarted: make(chan struct{}),
		headRequestStopped: make(chan struct{}),
		headRequestRelease: make(chan struct{}),
	}
	streamer := &TransactionStreamer{
		db:         rawdb.NewMemoryDatabase(),
		execClient: execClient,
	}
	Require(t, streamer.db.Put(schema.MessageCountKey, []byte{1}))
	streamer.StopWaiter.Start(t.Context(), streamer)
	t.Cleanup(func() {
		execClient.releaseHeadRequest()
		streamer.StopAndWait()
	})

	callerCtx, stopCaller := context.WithCancel(t.Context())
	defer stopCaller()
	result := make(chan error, 1)
	go func() {
		_, err := streamer.GetProcessedMessageCount(callerCtx)
		result <- err
	}()
	waitForProcessedMessageCountSignal(t, execClient.headRequestStarted, "execution head request to start")
	stopCaller()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected caller cancellation, got %v", err)
		}
	case <-time.After(processedMessageCountTestTimeout):
		execClient.releaseHeadRequest()
		select {
		case <-result:
		case <-time.After(processedMessageCountTestTimeout):
		}
		t.Fatal("GetProcessedMessageCount remained blocked after its caller stopped")
	}

	waitForProcessedMessageCountSignal(t, execClient.headRequestStopped, "execution head request to stop")
	if streamer.Stopped() {
		t.Fatal("transaction streamer stopped while canceling only the caller")
	}
}

// stubBatchDataProvider returns getErr from the GetSequencerMessageBytes* methods
// (the only ones exercised by these tests). All other methods return zero values
// to satisfy the BatchDataProvider interface. Tests can flip getErr to nil to
// simulate the inbox tracker catching up.
type stubBatchDataProvider struct {
	getErr error
}

func (p *stubBatchDataProvider) GetBatchCount() (uint64, error) { return 0, nil }
func (p *stubBatchDataProvider) GetBatchMessageCount(seqNum uint64) (arbutil.MessageIndex, error) {
	return 0, nil
}
func (p *stubBatchDataProvider) GetDelayedAcc(seqNum uint64) (common.Hash, error) {
	return common.Hash{}, nil
}
func (p *stubBatchDataProvider) GetSequencerMessageBytes(ctx context.Context, seqNum uint64) ([]byte, common.Hash, error) {
	return nil, common.Hash{}, p.getErr
}
func (p *stubBatchDataProvider) GetSequencerMessageBytesForParentBlock(ctx context.Context, seqNum uint64, parentChainBlock uint64) ([]byte, common.Hash, error) {
	return nil, common.Hash{}, p.getErr
}
func (p *stubBatchDataProvider) FindParentChainBlockContainingDelayed(ctx context.Context, index uint64) (uint64, error) {
	return 0, nil
}

// buildBatchPostingReportL2msg constructs a minimal L2msg payload that
// arbostypes.ParseBatchPostingReportMessageFields can decode. Layout:
//
//	batchTimestamp(32) | batchPosterAddr(20) | dataHash(32) | batchNum(32) | l1BaseFee(32)
//
// extraGas (uint64) is optional and intentionally omitted; the parser tolerates
// EOF after l1BaseFee.
func buildBatchPostingReportL2msg(batchNum uint64) []byte {
	out := make([]byte, 32+20+32+32+32)
	// batchNum sits in the low 8 bytes of the 4th 32-byte slot (offset 84+24=108).
	binary.BigEndian.PutUint64(out[108:], batchNum)
	return out
}

// buildL2NormalMessage returns a non-BatchPostingReport message that GetMessage
// will read without hitting batchDataProvider. Used to exercise the read-success
// branch of ExecuteNextMsg.
func buildL2NormalMessage() arbostypes.MessageWithMetadata {
	return arbostypes.MessageWithMetadata{
		Message: &arbostypes.L1IncomingMessage{
			Header: &arbostypes.L1IncomingMessageHeader{
				Kind:      arbostypes.L1MessageType_L2Message,
				RequestId: &common.Hash{},
				L1BaseFee: common.Big0,
			},
			L2msg: []byte{0x00},
		},
		DelayedMessagesRead: 1,
	}
}

// TestAccumulatorNotFoundErrSubstring guards the substring match in
// EphemeralErrorHandler against drift in AccumulatorNotFoundErr's text. The
// throttle in TransactionStreamer is initialised with AccumulatorNotFoundErr.Error()
// (i.e. "accumulator not found"); changing that string without updating the
// EphemeralErrorHandler initializer would silently break the throttle.
func TestAccumulatorNotFoundErrSubstring(t *testing.T) {
	const want = "accumulator not found"
	if !strings.Contains(AccumulatorNotFoundErr.Error(), want) {
		t.Fatalf("AccumulatorNotFoundErr.Error() must contain %q for the EphemeralErrorHandler substring match in ExecuteNextMsg to engage; got %q",
			want, AccumulatorNotFoundErr.Error())
	}
}

// TestLogReadMessageErrPicksMessage verifies that logReadMessageErr selects the
// descriptive message for AccumulatorNotFoundErr (via errors.Is, so wrapping is
// preserved) and the generic message for any other error.
func TestLogReadMessageErrPicksMessage(t *testing.T) {
	logHandler := testhelpers.InitTestLog(t, slog.LevelDebug)

	_, streamer, _, _ := NewTransactionStreamerForTest(t, t.Context(), common.Address{})

	// Wrapped sentinel → descriptive message.
	wrapped := fmt.Errorf("failed to fetch batch: %w: no metadata for batch 1225668", AccumulatorNotFoundErr)
	streamer.logReadMessageErr(wrapped, 42)
	if !logHandler.WasLogged("waiting for inbox tracker") {
		t.Fatal("expected descriptive 'waiting for inbox tracker' message for wrapped AccumulatorNotFoundErr")
	}
	if logHandler.WasLogged("failed to readMessage") {
		t.Fatal("did not expect generic 'failed to readMessage' message for AccumulatorNotFoundErr")
	}

	logHandler.Clear()
	streamer.accNotFoundErrHandler.Reset()

	// Unrelated error → generic message.
	streamer.logReadMessageErr(errors.New("some unrelated db error"), 42)
	if !logHandler.WasLogged("failed to readMessage") {
		t.Fatal("expected generic 'failed to readMessage' for non-accumulator error")
	}
	if logHandler.WasLogged("waiting for inbox tracker") {
		t.Fatal("did not expect descriptive message for unrelated error")
	}
}

// TestExecuteNextMsgEphemeralAccumulatorNotFound verifies that when a
// BatchPostingReport's batch metadata is missing, ExecuteNextMsg engages the
// ephemeral handler so the error doesn't log at ERROR on every retry.
func TestExecuteNextMsgEphemeralAccumulatorNotFound(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	exec, streamer, _, _ := NewTransactionStreamerForTest(t, ctx, common.Address{})

	if streamer.accNotFoundErrHandler == nil {
		t.Fatal("accNotFoundErrHandler should be initialized by NewTransactionStreamer")
	}
	handler := streamer.accNotFoundErrHandler

	stubProvider := &stubBatchDataProvider{
		getErr: fmt.Errorf("%w: no metadata for batch 1225668", AccumulatorNotFoundErr),
	}
	Require(t, streamer.SetBatchDataProvider(stubProvider, nil))

	// StopWaiter context only; skip Start to avoid the executeMessages goroutine
	// racing on FirstOccurrence.
	streamer.StopWaiter.Start(ctx, streamer)
	defer streamer.StopAndWait()
	Require(t, exec.Start(ctx))
	defer exec.StopAndWait()

	// DelayedMessagesRead != 0 plus a non-failing FindParentChainBlockContainingDelayed
	// steers FillInBatchGasFields toward GetSequencerMessageBytesForParentBlock; the
	// stub fails both byte-fetch methods identically so the dispatch detail isn't
	// load-bearing for this test. Init message is auto-added at idx 0 by
	// NewTransactionStreamerForTest → AddFakeInitMessage.
	batchPostingReport := arbostypes.MessageWithMetadata{
		Message: &arbostypes.L1IncomingMessage{
			Header: &arbostypes.L1IncomingMessageHeader{
				Kind:      arbostypes.L1MessageType_BatchPostingReport,
				RequestId: &common.Hash{},
				L1BaseFee: common.Big0,
			},
			L2msg: buildBatchPostingReportL2msg(1225668),
		},
		DelayedMessagesRead: 1,
	}
	if !batchPostingReport.Message.IsBatchGasFieldsMissing() {
		t.Fatal("batch posting report test fixture must have IsBatchGasFieldsMissing() == true; otherwise ExecuteNextMsg won't trigger the batch fetcher")
	}
	Require(t, streamer.AddMessages(1, false, []arbostypes.MessageWithMetadata{batchPostingReport}, nil))

	// Confirm the error chain still produces AccumulatorNotFoundErr; important
	// because the handler matches on substring "accumulator not found".
	_, err := streamer.GetMessage(1)
	if err == nil {
		t.Fatal("expected GetMessage to fail with AccumulatorNotFoundErr")
	}
	if !errors.Is(err, AccumulatorNotFoundErr) {
		t.Fatalf("expected error chain to contain AccumulatorNotFoundErr, got: %v", err)
	}

	// exec head is 0 (genesis built from init), consensusHead is 1 (batch posting
	// report), so msgIdxToExecute = 1: ExecuteNextMsg attempts the read and fails.
	streamer.ExecuteNextMsg(ctx)
	if handler.FirstOccurrence.Equal(time.Time{}) {
		t.Fatal("expected handler to engage after AccumulatorNotFoundErr from ExecuteNextMsg, but FirstOccurrence is still zero")
	}
}

func TestExecuteNextMsgYieldsWhileBlockProductionMutexHeld(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	exec, streamer, _, _ := NewTransactionStreamerForTest(t, ctx, common.Address{})

	streamer.StopWaiter.Start(ctx, streamer)
	defer streamer.StopAndWait()
	Require(t, exec.Start(ctx))
	defer exec.StopAndWait()

	// consensusHead=1, execHead=0, so ExecuteNextMsg would otherwise have work.
	Require(t, streamer.AddMessages(1, false, []arbostypes.MessageWithMetadata{buildL2NormalMessage()}, nil))

	execHeadBefore, err := exec.HeadMessageIndex()
	Require(t, err)

	// Simulate a concurrent block producer holding the gate.
	streamer.blockProductionMutex.Lock()

	done := make(chan bool, 1)
	go func() { done <- streamer.ExecuteNextMsg(ctx) }()

	select {
	case again := <-done:
		if again {
			t.Fatal("ExecuteNextMsg should return false (yield) while blockProductionMutex is held")
		}
	case <-time.After(2 * time.Second):
		streamer.blockProductionMutex.Unlock()
		t.Fatal("ExecuteNextMsg blocked on blockProductionMutex; expected non-blocking TryLock yield")
	}

	execHeadAfter, err := exec.HeadMessageIndex()
	Require(t, err)
	if execHeadAfter != execHeadBefore {
		t.Fatalf("exec head advanced (%d -> %d) while blockProductionMutex was held; digest was not gated", execHeadBefore, execHeadAfter)
	}

	streamer.blockProductionMutex.Unlock()
}

type checkResultFixture struct {
	streamer     *TransactionStreamer
	db           ethdb.Database
	fatalErrChan chan error
	info         *arbostypes.MessageWithMetadataAndBlockInfo
	msgResult    *execution.MessageResult
}

// Wires a streamer with the given config and pre-populates the cleanup-branch preconditions
func newCheckResultMismatchFixture(t *testing.T, cfg TransactionStreamerConfig) checkResultFixture {
	t.Helper()
	fatalErrChan := make(chan error, 1)
	db := rawdb.NewMemoryDatabase()
	s := &TransactionStreamer{
		db:                     db,
		fatalErrChan:           fatalErrChan,
		config:                 func() *TransactionStreamerConfig { return &cfg },
		trackBlockMetadataFrom: 1,
	}
	Require(t, db.Put(dbKey(schema.BlockMetadataInputFeedPrefix, 42), []byte{0xcd}))
	feedHash := common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111")
	localHash := common.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222")
	return checkResultFixture{
		streamer:     s,
		db:           db,
		fatalErrChan: fatalErrChan,
		info: &arbostypes.MessageWithMetadataAndBlockInfo{
			MessageWithMeta: arbostypes.MessageWithMetadata{},
			BlockHash:       &feedHash,
			BlockMetadata:   common.BlockMetadata{0xab},
		},
		msgResult: &execution.MessageResult{BlockHash: localHash},
	}
}

// BlockMetadata + trackBlockMetadataFrom are set so the cleanup branch is
// reachable; the assertion is that the shutdown path skips it (no mutation).
func TestCheckResultShutdownOnMismatch(t *testing.T) {
	logHandler := testhelpers.InitTestLog(t, slog.LevelDebug)

	if !DefaultTransactionStreamerConfig.ShutdownOnBlockhashMismatch {
		t.Fatal("DefaultTransactionStreamerConfig.ShutdownOnBlockhashMismatch must be true; the safe default was flipped intentionally")
	}

	f := newCheckResultMismatchFixture(t, DefaultTransactionStreamerConfig)

	if f.streamer.checkResult(42, f.msgResult, f.info) {
		t.Fatal("expected checkResult to return false (halt) on mismatch with shutdown flag set")
	}

	if !logHandler.WasLogged(BlockHashFromFeedMismatchLogMsg) {
		t.Error("expected BlockHashFromFeedMismatchLogMsg to be logged")
	}
	if !logHandler.WasLogged("shutdown-on-blockhash-mismatch=false") {
		t.Error("expected override-hint log naming the override flag")
	}

	select {
	case err := <-f.fatalErrChan:
		msg := err.Error()
		for _, want := range []string{BlockHashFromFeedMismatchLogMsg, "42", "1111", "2222"} {
			if !strings.Contains(msg, want) {
				t.Errorf("fatal err missing %q; got: %v", want, err)
			}
		}
	case <-time.After(time.Second):
		t.Fatal("expected a fatal error on fatalErrChan")
	}

	hadOld, err := f.db.Has(dbKey(schema.BlockMetadataInputFeedPrefix, 42))
	Require(t, err)
	if !hadOld {
		t.Error("shutdown path must not delete pre-existing blockMetadata")
	}
	hasMissing, err := f.db.Has(dbKey(schema.MissingBlockMetadataInputFeedPrefix, 42))
	Require(t, err)
	if hasMissing {
		t.Error("shutdown path must not write the Missing marker")
	}
}

func TestCheckResultOverrideContinues(t *testing.T) {
	cfg := DefaultTransactionStreamerConfig
	cfg.ShutdownOnBlockhashMismatch = false
	f := newCheckResultMismatchFixture(t, cfg)

	if !f.streamer.checkResult(42, f.msgResult, f.info) {
		t.Fatal("expected checkResult to return true (continue) when shutdown flag is off")
	}

	select {
	case err := <-f.fatalErrChan:
		t.Fatalf("did not expect a fatal error in override mode: %v", err)
	default:
	}

	hadOld, err := f.db.Has(dbKey(schema.BlockMetadataInputFeedPrefix, 42))
	Require(t, err)
	if hadOld {
		t.Error("expected stale blockMetadata to be deleted by override path")
	}
	hasMissing, err := f.db.Has(dbKey(schema.MissingBlockMetadataInputFeedPrefix, 42))
	Require(t, err)
	if !hasMissing {
		t.Error("expected MissingBlockMetadata marker to be written by override path")
	}
}

func TestCheckResultMatchingHashes(t *testing.T) {
	fatalErrChan := make(chan error, 1)
	cfg := DefaultTransactionStreamerConfig
	s := &TransactionStreamer{
		db:           rawdb.NewMemoryDatabase(),
		fatalErrChan: fatalErrChan,
		config:       func() *TransactionStreamerConfig { return &cfg },
	}
	h := common.HexToHash("0xabcd000000000000000000000000000000000000000000000000000000000000")
	info := &arbostypes.MessageWithMetadataAndBlockInfo{
		MessageWithMeta: arbostypes.MessageWithMetadata{},
		BlockHash:       &h,
		BlockMetadata:   nil,
	}
	msgResult := &execution.MessageResult{BlockHash: h}

	if !s.checkResult(42, msgResult, info) {
		t.Fatal("matching hashes should return true")
	}
	select {
	case err := <-fatalErrChan:
		t.Fatalf("did not expect fatal err on matching hashes: %v", err)
	default:
	}
}

func newCheckStoredResultFixture(t *testing.T) checkResultFixture {
	t.Helper()
	cfg := DefaultTransactionStreamerConfig
	cfg.ShutdownOnBlockhashMismatch = false
	cfg.Dangerous.CheckStoredResultBlockhash = true
	return newCheckResultMismatchFixture(t, cfg)
}

func storeResultForTest(t *testing.T, f checkResultFixture, hash common.Hash) {
	t.Helper()
	batch := f.db.NewBatch()
	Require(t, f.streamer.storeResult(42, execution.MessageResult{BlockHash: hash}, batch))
	Require(t, batch.Write())
}

func TestCheckResultStoredMissingHalts(t *testing.T) {
	logHandler := testhelpers.InitTestLog(t, slog.LevelDebug)
	f := newCheckStoredResultFixture(t)

	if f.streamer.checkResult(42, f.msgResult, f.info) {
		t.Fatal("expected halt when no stored result exists, regardless of shutdown-on-blockhash-mismatch")
	}
	if !logHandler.WasLogged("couldn't load result") {
		t.Error("expected missing-stored-result log")
	}
	select {
	case err := <-f.fatalErrChan:
		if !strings.Contains(err.Error(), "42") {
			t.Errorf("fatal err missing msgIdx; got: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("expected a fatal error on fatalErrChan")
	}
}

func TestCheckResultStoredUndecodableHalts(t *testing.T) {
	logHandler := testhelpers.InitTestLog(t, slog.LevelDebug)
	f := newCheckStoredResultFixture(t)
	Require(t, f.db.Put(dbKey(schema.MessageResultPrefix, 42), []byte{0x80}))

	if f.streamer.checkResult(42, f.msgResult, f.info) {
		t.Fatal("expected halt when the stored result cannot be decoded")
	}
	if !logHandler.WasLogged("Failed to decode rlp of MessageResult") {
		t.Error("expected decode-failure log")
	}
	select {
	case err := <-f.fatalErrChan:
		if !strings.Contains(err.Error(), "couldn't load result") {
			t.Errorf("unexpected fatal err: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("expected a fatal error on fatalErrChan")
	}
}

func TestCheckResultStoredMismatchHalts(t *testing.T) {
	logHandler := testhelpers.InitTestLog(t, slog.LevelDebug)
	f := newCheckStoredResultFixture(t)
	storeResultForTest(t, f, common.HexToHash("0x3333333333333333333333333333333333333333333333333333333333333333"))

	if f.streamer.checkResult(42, f.msgResult, f.info) {
		t.Fatal("expected halt on stored-result mismatch even with shutdown-on-blockhash-mismatch=false")
	}
	if !logHandler.WasLogged(BlockHashFromStoredResultMismatchLogMsg) {
		t.Error("expected BlockHashFromStoredResultMismatchLogMsg to be logged")
	}
	if logHandler.WasLogged(BlockHashFromFeedMismatchLogMsg) {
		t.Error("feed check must not run after a stored-result halt")
	}
	select {
	case err := <-f.fatalErrChan:
		for _, want := range []string{BlockHashFromStoredResultMismatchLogMsg, "42", "3333", "2222"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("fatal err missing %q; got: %v", want, err)
			}
		}
	case <-time.After(time.Second):
		t.Fatal("expected a fatal error on fatalErrChan")
	}
	hadOld, err := f.db.Has(dbKey(schema.BlockMetadataInputFeedPrefix, 42))
	Require(t, err)
	if !hadOld {
		t.Error("stored-result halt must not delete feed blockMetadata")
	}
}

func TestCheckResultStoredMatchFallsThroughToFeed(t *testing.T) {
	logHandler := testhelpers.InitTestLog(t, slog.LevelDebug)
	f := newCheckStoredResultFixture(t)
	storeResultForTest(t, f, f.msgResult.BlockHash)

	if !f.streamer.checkResult(42, f.msgResult, f.info) {
		t.Fatal("expected continue: stored result matches and the feed mismatch is overridden")
	}
	if logHandler.WasLogged(BlockHashFromStoredResultMismatchLogMsg) {
		t.Error("did not expect a stored-result mismatch log")
	}
	if !logHandler.WasLogged(BlockHashFromFeedMismatchLogMsg) {
		t.Error("expected the feed check to run after the stored check passed")
	}
	select {
	case err := <-f.fatalErrChan:
		t.Fatalf("did not expect a fatal error: %v", err)
	default:
	}
	hasMissing, err := f.db.Has(dbKey(schema.MissingBlockMetadataInputFeedPrefix, 42))
	Require(t, err)
	if !hasMissing {
		t.Error("expected the feed override path to write the Missing marker")
	}
}

type stubExecutionSequencer struct {
	execution.ExecutionSequencer
	startResult *execution.SequencedMsg
	startWait   time.Duration
	startCalls  int
	appendErr   error
	appendCalls int
	endErrs     []error
}

func (s *stubExecutionSequencer) IsActive() bool { return true }

func (s *stubExecutionSequencer) StartSequencing(ctx context.Context) (*execution.SequencedMsg, time.Duration) {
	s.startCalls++
	return s.startResult, s.startWait
}

func (s *stubExecutionSequencer) EndSequencing(ctx context.Context, errWhileSequencing error) {
	s.endErrs = append(s.endErrs, errWhileSequencing)
}

func (s *stubExecutionSequencer) AppendLastSequencedBlock() error {
	s.appendCalls++
	return s.appendErr
}

func setupTriggerSequencingTest(t *testing.T, ctx context.Context) (*TransactionStreamer, *stubExecutionSequencer) {
	t.Helper()
	_, streamer, _, _ := NewTransactionStreamerForTest(t, ctx, common.Address{})
	stub := &stubExecutionSequencer{}
	streamer.execSequencer = containers.Some[execution.ExecutionSequencer](stub)
	return streamer, stub
}

func sequencedMsgAtIdx(msgIdx arbutil.MessageIndex) *execution.SequencedMsg {
	return &execution.SequencedMsg{
		MsgIdx:      msgIdx,
		MsgWithMeta: buildL2NormalMessage(),
		MsgResult:   &execution.MessageResult{},
	}
}

// A failed exec-chain append after the message was durably written must count
// as a successful turn (EndSequencing sees nil) and back off so ExecuteNextMsg
// can digest the durable message, instead of the historical zero-backoff spin.
func TestTriggerSequencingAppendFailureCommitsTurnAndBacksOff(t *testing.T) {
	ctx := t.Context()
	streamer, stub := setupTriggerSequencingTest(t, ctx)
	stub.startResult = sequencedMsgAtIdx(1)
	stub.appendErr = errors.New("append failed")

	delay := streamer.triggerSequencing(ctx)

	if want := streamer.config().ExecuteMessageLoopDelay; delay != want {
		t.Errorf("triggerSequencing returned %v, want backoff %v", delay, want)
	}
	if len(stub.endErrs) != 1 || stub.endErrs[0] != nil {
		t.Errorf("EndSequencing errs = %v, want exactly one nil (append failure is exec-local; the message is durable)", stub.endErrs)
	}
	head, err := streamer.GetHeadMessageIndex()
	Require(t, err)
	if head != 1 {
		t.Errorf("consensus head = %d, want 1 (message durably written)", head)
	}
}

func TestTriggerSequencingWriteFailureEndsTurnWithErrorAndBacksOff(t *testing.T) {
	ctx := t.Context()
	streamer, stub := setupTriggerSequencingTest(t, ctx)
	// Wrong msgIdx (expected is 1) makes WriteSequencedMsg fail before any write.
	stub.startResult = sequencedMsgAtIdx(5)

	delay := streamer.triggerSequencing(ctx)

	if want := streamer.config().ExecuteMessageLoopDelay; delay != want {
		t.Errorf("triggerSequencing returned %v, want backoff %v", delay, want)
	}
	if len(stub.endErrs) != 1 || stub.endErrs[0] == nil {
		t.Errorf("EndSequencing errs = %v, want exactly one non-nil write error", stub.endErrs)
	}
	if stub.appendCalls != 0 {
		t.Errorf("AppendLastSequencedBlock called %d times after a failed write, want 0", stub.appendCalls)
	}
}

func TestTriggerSequencingYieldsWhileExecBehindConsensus(t *testing.T) {
	ctx := t.Context()
	streamer, stub := setupTriggerSequencingTest(t, ctx)
	// StopWaiter context only (AddMessages needs it); skip Start to keep the
	// sequencing/execution loops out of the test.
	streamer.StopWaiter.Start(ctx, streamer)
	defer streamer.StopAndWait()
	// consensusHead=1, execHead=0: exec must catch up via ExecuteNextMsg before
	// sequencing may resume.
	Require(t, streamer.AddMessages(1, false, []arbostypes.MessageWithMetadata{buildL2NormalMessage()}, nil))

	delay := streamer.triggerSequencing(ctx)

	if want := streamer.config().ExecuteMessageLoopDelay; delay != want {
		t.Errorf("triggerSequencing returned %v, want backoff %v", delay, want)
	}
	if stub.startCalls != 0 {
		t.Errorf("StartSequencing called %d times while exec is behind consensus, want 0", stub.startCalls)
	}
	if len(stub.endErrs) != 0 {
		t.Errorf("EndSequencing errs = %v, want none (no turn started)", stub.endErrs)
	}
}

func TestTriggerSequencingYieldsWhileConsensusEmpty(t *testing.T) {
	ctx := t.Context()
	streamer, stub := setupTriggerSequencingTest(t, ctx)
	// consensusHead=none, execHead=0: a MEL node before the extractor delivers
	// the init message. Sequencing now would write msgIdx 1 where 0 is expected.
	Require(t, setMessageCount(streamer.db, 0))

	delay := streamer.triggerSequencing(ctx)

	if want := streamer.config().ExecuteMessageLoopDelay; delay != want {
		t.Errorf("triggerSequencing returned %v, want backoff %v", delay, want)
	}
	if stub.startCalls != 0 {
		t.Errorf("StartSequencing called %d times while consensus is empty, want 0", stub.startCalls)
	}
	if len(stub.endErrs) != 0 {
		t.Errorf("EndSequencing errs = %v, want none (no turn started)", stub.endErrs)
	}
}

func TestTriggerSequencingIdleTurnReturnsThrottleWait(t *testing.T) {
	ctx := t.Context()
	streamer, stub := setupTriggerSequencingTest(t, ctx)
	stub.startWait = 50 * time.Millisecond

	delay := streamer.triggerSequencing(ctx)

	if delay <= 0 || delay > stub.startWait {
		t.Errorf("triggerSequencing returned %v, want in (0, %v]", delay, stub.startWait)
	}
	if stub.startCalls != 1 {
		t.Errorf("StartSequencing called %d times, want 1", stub.startCalls)
	}
	if len(stub.endErrs) != 1 || stub.endErrs[0] != nil {
		t.Errorf("EndSequencing errs = %v, want exactly one nil", stub.endErrs)
	}
}

// TestExecuteNextMsgResetsHandlerOnReadSuccess verifies the production-side
// Reset placement in ExecuteNextMsg: when both reads succeed, FirstOccurrence
// is cleared before DigestMessage. A regression that moved the Reset to end-of-function
// would leave FirstOccurrence stale if DigestMessage failed, and this test would catch it.
func TestExecuteNextMsgResetsHandlerOnReadSuccess(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	exec, streamer, _, _ := NewTransactionStreamerForTest(t, ctx, common.Address{})

	streamer.StopWaiter.Start(ctx, streamer)
	defer streamer.StopAndWait()
	Require(t, exec.Start(ctx))
	defer exec.StopAndWait()

	// Add a non-batch-posting-report message so GetMessage succeeds without
	// hitting batchDataProvider.
	Require(t, streamer.AddMessages(1, false, []arbostypes.MessageWithMetadata{buildL2NormalMessage()}, nil))

	// Pre-engage the handler as if a prior accumulator-not-found error had fired.
	handler := streamer.accNotFoundErrHandler
	*handler.FirstOccurrence = time.Now().Add(-30 * time.Second)

	// ExecuteNextMsg: reads idx 1 successfully (no batch fetching), so the
	// production Reset at the post-read-success site fires. DigestMessage may
	// fail on the synthetic L2 message, but Reset has already happened.
	streamer.ExecuteNextMsg(ctx)

	if !handler.FirstOccurrence.Equal(time.Time{}) {
		t.Fatal("expected ExecuteNextMsg's post-read-success Reset to clear FirstOccurrence")
	}
}
