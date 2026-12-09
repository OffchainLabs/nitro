// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbnode

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/pflag"

	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/arbnode/mel"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/util/headerreader"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

type MessageSyncProgressFetcher interface {
	GetFinalizedMsgCount(ctx context.Context) (arbutil.MessageIndex, error)
	GetMsgCount() (arbutil.MessageIndex, error)
	GetSyncProgress(ctx context.Context) (mel.MessageSyncProgress, error)
	GetL1Reader() *headerreader.HeaderReader
}

type SyncMonitor struct {
	stopwaiter.StopWaiter
	config              func() *SyncMonitorConfig
	txStreamer          *TransactionStreamer
	coordinator         *SeqCoordinator
	feedInputEnabled    bool
	initialized         bool
	feedStartedAt       atomic.Pointer[time.Time]
	syncProgressFetcher MessageSyncProgressFetcher

	syncTargetLock sync.Mutex
	nextSyncTarget arbutil.MessageIndex
	syncTarget     arbutil.MessageIndex
}

func NewSyncMonitor(config func() *SyncMonitorConfig) *SyncMonitor {
	return &SyncMonitor{
		config: config,
	}
}

type SyncMonitorConfig struct {
	MsgLag          time.Duration `koanf:"msg-lag"`
	FeedWaitTimeout time.Duration `koanf:"feed-wait-timeout"`
}

var DefaultSyncMonitorConfig = SyncMonitorConfig{
	MsgLag:          time.Second,
	FeedWaitTimeout: 5 * time.Minute,
}

var TestSyncMonitorConfig = SyncMonitorConfig{
	MsgLag: time.Millisecond * 10,
}

func SyncMonitorConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Duration(prefix+".msg-lag", DefaultSyncMonitorConfig.MsgLag, "allowed msg lag while still considered in sync")
	f.Duration(prefix+".feed-wait-timeout", DefaultSyncMonitorConfig.FeedWaitTimeout, "on a node with a feed input and no sequencer coordinator, how long after the feed client starts to report not synced while waiting for the first feed message, since until then the sync target only reflects the local database and L1 (0 disables the wait)")
}

func (s *SyncMonitor) Initialize(syncProgressFetcher MessageSyncProgressFetcher, txStreamer *TransactionStreamer, coordinator *SeqCoordinator, feedInputEnabled bool) {
	s.syncProgressFetcher = syncProgressFetcher
	s.txStreamer = txStreamer
	s.coordinator = coordinator
	s.feedInputEnabled = feedInputEnabled
	s.initialized = true
}

// MarkFeedStarted starts the feed wait timeout. The node calls it once the feed
// client starts, which only happens after the inbox reader catches up with L1.
func (s *SyncMonitor) MarkFeedStarted() {
	now := time.Now()
	s.feedStartedAt.Store(&now)
}

// waitingForFeed reports whether the node relies on the feed for messages
// newer than L1 but has not received any yet. A coordinator reads the remote
// message count from redis on every sync target update, so it never waits.
// The timeout runs from when the feed client started, so a slow L1 catch-up
// doesn't use it up before the feed has had a chance to connect.
func (s *SyncMonitor) waitingForFeed() bool {
	if !s.feedInputEnabled || s.coordinator != nil || s.txStreamer.ReceivedFeedMessage() {
		return false
	}
	timeout := s.config().FeedWaitTimeout
	if timeout <= 0 {
		return false
	}
	startedAt := s.feedStartedAt.Load()
	return startedAt == nil || time.Since(*startedAt) < timeout
}

func (s *SyncMonitor) updateSyncTarget(ctx context.Context) time.Duration {
	nextSyncTarget, err := s.maxMessageCount()
	s.syncTargetLock.Lock()
	defer s.syncTargetLock.Unlock()
	if err == nil {
		s.syncTarget = s.nextSyncTarget
		s.nextSyncTarget = nextSyncTarget
	} else {
		log.Warn("failed reading max msg count", "err", err)
		s.nextSyncTarget = 0
		s.syncTarget = 0
	}
	return s.config().MsgLag
}

// note: if this returns 0 - node is not synced (init message is 1)
func (s *SyncMonitor) SyncTargetMessageCount() arbutil.MessageIndex {
	s.syncTargetLock.Lock()
	defer s.syncTargetLock.Unlock()
	return s.syncTarget
}

func (s *SyncMonitor) GetFinalizedMsgCount(ctx context.Context) (arbutil.MessageIndex, error) {
	if s.syncProgressFetcher == nil {
		log.Warn("GetFinalizedMsgCount called but syncProgressFetcher is nil")
		return 0, nil
	}
	return s.syncProgressFetcher.GetFinalizedMsgCount(ctx)
}

func (s *SyncMonitor) GetMaxMessageCount() (arbutil.MessageIndex, error) {
	return s.maxMessageCount()
}

func (s *SyncMonitor) maxMessageCount() (arbutil.MessageIndex, error) {
	msgCount, err := s.txStreamer.GetMessageCount()
	if err != nil {
		return 0, err
	}

	pending := s.txStreamer.FeedPendingMessageCount()
	if pending > msgCount {
		msgCount = pending
	}

	if s.syncProgressFetcher != nil {
		fetched, err := s.syncProgressFetcher.GetMsgCount()
		if err != nil {
			return msgCount, err
		}
		msgCount = max(msgCount, fetched)
	}

	if s.coordinator != nil {
		coordinatorMessageCount, err := s.coordinator.GetRemoteMsgCount() //NOTE: this creates a remote call
		if err != nil {
			return msgCount, err
		}
		if coordinatorMessageCount > msgCount {
			msgCount = coordinatorMessageCount
		}
	}

	return msgCount, nil
}

func (s *SyncMonitor) FullSyncProgressMap() map[string]interface{} {
	res := make(map[string]interface{})

	if !s.Started() {
		res["err"] = "notStarted"
		return res
	}

	if !s.initialized {
		res["err"] = "uninitialized"
		return res
	}

	syncTarget := s.SyncTargetMessageCount()
	res["consensusSyncTargetMsgCount"] = syncTarget

	maxMsgCount, err := s.maxMessageCount()
	if err != nil {
		res["maxMessageCountError"] = err.Error()
		return res
	}
	res["maxMessageCount"] = maxMsgCount

	msgCount, err := s.txStreamer.GetMessageCount()
	if err != nil {
		res["msgCountError"] = err.Error()
		return res
	}
	res["msgCount"] = msgCount

	res["feedPendingMessageCount"] = s.txStreamer.FeedPendingMessageCount()
	if s.waitingForFeed() {
		res["waitingForFirstFeedMessage"] = true
	}

	if s.syncProgressFetcher != nil {
		progress, err := s.syncProgressFetcher.GetSyncProgress(s.GetContext())
		if err != nil {
			log.Error("Error getting sync progress", "err", err)
			res["batchMetadataError"] = err.Error()
		} else {
			res["batchSeen"] = progress.BatchSeen
			res["batchProcessed"] = progress.BatchProcessed
			if progress.BatchProcessed > 0 {
				res["messageOfProcessedBatch"] = progress.MsgCount
			}
		}

		l1reader := s.syncProgressFetcher.GetL1Reader()
		if l1reader != nil {
			header, err := l1reader.LastHeaderWithError()
			if err != nil {
				res["lastL1HeaderErr"] = err
			}
			if header != nil {
				res["lastL1BlockNum"] = header.Number
				res["lastl1BlockHash"] = header.Hash()
			}
		}
	}

	if s.coordinator != nil {
		coordinatorMessageCount, err := s.coordinator.GetRemoteMsgCount() //NOTE: this creates a remote call
		if err != nil {
			res["coordinatorMsgCountError"] = err.Error()
		} else {
			res["coordinatorMessageCount"] = coordinatorMessageCount
		}
	}

	return res
}

func (s *SyncMonitor) SyncProgressMap() map[string]interface{} {
	if s.Synced() {
		return make(map[string]interface{})
	}

	return s.FullSyncProgressMap()
}

func (s *SyncMonitor) Start(ctx_in context.Context) {
	s.StopWaiter.Start(ctx_in, s)
	s.CallIteratively(s.updateSyncTarget)
}

// SyncReadiness identifies the first unmet condition of the existing Synced
// predicate. It is a local diagnostic, not a finality or admission guarantee.
type SyncReadiness string

const (
	SyncReady                  SyncReadiness = "ready"
	SyncNotStarted             SyncReadiness = "not_started"
	SyncUninitialized          SyncReadiness = "uninitialized"
	SyncTargetUnavailable      SyncReadiness = "target_unavailable"
	SyncMessageCountError      SyncReadiness = "message_count_error"
	SyncMessageLag             SyncReadiness = "message_lag"
	SyncBatchProgressError     SyncReadiness = "batch_progress_error"
	SyncBatchTargetUnavailable SyncReadiness = "batch_target_unavailable"
	SyncBatchLag               SyncReadiness = "batch_lag"
)

func (s *SyncMonitor) Synced() bool {
	return s.Readiness() == SyncReady
}

// Readiness evaluates the same conditions as Synced, without additional
// queries or exposing raw upstream errors. Observations are not atomic.
func (s *SyncMonitor) Readiness() SyncReadiness {
	if !s.Started() {
		return SyncNotStarted
	}
	if !s.initialized {
		return SyncUninitialized
	}
	if s.waitingForFeed() {
		return false
	}
	syncTarget := s.SyncTargetMessageCount()
	if syncTarget == 0 {
		return SyncTargetUnavailable
	}

	msgCount, err := s.txStreamer.GetMessageCount()
	if err != nil {
		return SyncMessageCountError
	}

	if syncTarget > msgCount {
		return SyncMessageLag
	}
	if s.syncProgressFetcher != nil {
		progress, err := s.syncProgressFetcher.GetSyncProgress(s.GetContext())
		if err != nil {
			log.Error("Error getting sync progress", "err", err)
			return SyncBatchProgressError
		}
		if progress.BatchSeen == 0 {
			return SyncBatchTargetUnavailable
		}
		if progress.BatchProcessed < progress.BatchSeen {
			return SyncBatchLag
		}
	}
	return SyncReady
}
