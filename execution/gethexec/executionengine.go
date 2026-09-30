// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//go:build !wasm

package gethexec

/*
#cgo CFLAGS: -g -I../../target/include/
#cgo LDFLAGS: ${SRCDIR}/../../target/lib/libstylus.a -ldl -lm
#include "arbitrator.h"
*/
import "C"

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path"
	"runtime/debug"
	"runtime/pprof"
	"runtime/trace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ethereum/go-ethereum/arbitrum"
	"github.com/ethereum/go-ethereum/arbitrum/filter"
	"github.com/ethereum/go-ethereum/arbitrum/multigas"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos"
	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbos/l1pricing"
	"github.com/offchainlabs/nitro/arbos/programs"
	arbosutil "github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/consensus"
	"github.com/offchainlabs/nitro/execution"
	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/execution/gethexec/eventfilter"
	"github.com/offchainlabs/nitro/transactionfeed"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/changefeed"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/sharedmetrics"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

var (
	l1GasPriceEstimateGauge               = metrics.NewRegisteredGauge("arb/l1gasprice/estimate", nil)
	baseFeeGauge                          = metrics.NewRegisteredGauge("arb/block/basefee", nil)
	blockGasUsedHistogram                 = metrics.NewRegisteredHistogram("arb/block/gasused", nil, metrics.NewBoundedHistogramSample())
	txCountHistogram                      = metrics.NewRegisteredHistogram("arb/block/transactions/count", nil, metrics.NewBoundedHistogramSample())
	txGasUsedHistogram                    = metrics.NewRegisteredHistogram("arb/block/transactions/gasused", nil, metrics.NewBoundedHistogramSample())
	gasUsedSinceStartupCounter            = metrics.NewRegisteredCounter("arb/gas_used", nil)
	multiGasUsedSinceStartupCounters      = make([]*metrics.Counter, multigas.NumResourceKind)
	totalMultiGasUsedSinceStartupCounter  = metrics.NewRegisteredCounter("arb/multigas_used/total", nil)
	blockExecutionTimer                   = metrics.NewRegisteredHistogram("arb/block/execution", nil, metrics.NewBoundedHistogramSample())
	blockWriteToDbTimer                   = metrics.NewRegisteredHistogram("arb/block/writetodb", nil, metrics.NewBoundedHistogramSample())
	delayedSequencerFilteredTxWaitSeconds = metrics.NewRegisteredGauge("arb/delayedsequencer/filtered_tx_wait_seconds", nil)
)

var (
	ResultNotFound        = errors.New("result not found")
	BlockNumBeforeGenesis = errors.New("block number is before genesis")
)

// filteredTxLogInterval throttles the repeated logs emitted while halted on a filtered tx.
const filteredTxLogInterval = 5 * time.Minute

// ErrFilteredDelayedMessage is returned when a delayed message contains transactions
// that touch filtered addresses. The sequencer should halt and wait for the tx hashes
// to be added to the onchain filter before retrying.
type ErrFilteredDelayedMessage struct {
	TxHashes      []common.Hash
	DelayedMsgIdx uint64
}

func (e *ErrFilteredDelayedMessage) Error() string {
	return fmt.Sprintf("delayed message %d: %d tx(es) touch filtered addresses: %v",
		e.DelayedMsgIdx, len(e.TxHashes), e.TxHashes)
}

// ErrDelayedTxFiltered is an internal error used during block production to signal
// that a transaction touched a filtered address and is not in the onchain filter.
var ErrDelayedTxFiltered = errors.New("delayed transaction filtered")

// transactionBroadcaster is the subset of transactionfeed.Server functionality used
// by the execution engine to broadcast transactions as they are accepted.
type transactionBroadcaster interface {
	BroadcastTransaction(msg *transactionfeed.TransactionFeedMessage)
}

// DelayedFilteringSequencingHooks extends NoopSequencingHooks with address filtering
// for delayed message processing. Builds FilteredTxReport entries for txs that touch
// filtered addresses and are not in the onchain filter. After block production, the
// caller checks pendingFilteredTxReports and returns ErrFilteredDelayedMessage if any.
type DelayedFilteringSequencingHooks struct {
	arbos.NoopSequencingHooks
	filteredTxHashes         []common.Hash
	pendingFilteredTxReports []addressfilter.FilteredTxReport
	eventFilter              *eventfilter.EventFilter
	inboxRequestId           common.Hash
	chainID                  uint64
}

func NewDelayedFilteringSequencingHooks(txes types.Transactions, ef *eventfilter.EventFilter, inboxRequestId common.Hash, chainID uint64) *DelayedFilteringSequencingHooks {
	return &DelayedFilteringSequencingHooks{
		NoopSequencingHooks: *arbos.NewNoopSequencingHooks(txes),
		eventFilter:         ef,
		inboxRequestId:      inboxRequestId,
		chainID:             chainID,
	}
}

func touchAddresses(db *state.StateDB, tx *types.Transaction, sender common.Address) {
	db.TouchAddress(&filter.FilteredAddressWithReason{Address: sender, FilterReason: filter.FilterReason{Reason: filter.ReasonFrom, EventRuleMatch: nil}})
	if tx.To() != nil {
		db.TouchAddress(&filter.FilteredAddressWithReason{Address: *tx.To(), FilterReason: filter.FilterReason{Reason: filter.ReasonTo, EventRuleMatch: nil}})
	}
	// For tx types whose sender is aliased by the L1 bridge, also check the
	// original L1 address, since the restricted address list contains original
	// (non-aliased) addresses. Submit retryables and deposits are aliased
	// unconditionally by the Inbox but are special-cased here rather than added
	// to DoesTxTypeAlias, which ArbSys.WasMyCallersAddressAliased also relies
	// on.
	txType := tx.Type()
	if arbosutil.DoesTxTypeAlias(&txType) || txType == types.ArbitrumSubmitRetryableTxType || txType == types.ArbitrumDepositTxType {
		db.TouchAddress(&filter.FilteredAddressWithReason{Address: arbosutil.InverseRemapL1Address(sender), FilterReason: filter.FilterReason{Reason: filter.ReasonDealiasedFrom, EventRuleMatch: nil}})
	}
}

// PostTxFilter touches To/From addresses and checks IsAddressFiltered.
// Builds a FilteredTxReport and returns ErrSeqFilter for filtered txs.
// For redeems, returns ErrSeqFilter without a report (originating tx is
// collected in TxFailed after group rollback).
func (f *DelayedFilteringSequencingHooks) PostTxFilter(header *types.Header, db *state.StateDB, a *arbosState.ArbosState, tx *types.Transaction, sender common.Address, dataGas uint64, result *core.ExecutionResult, positionInBlock int) error {
	touchAddresses(db, tx, sender)
	applyEventFilter(f.eventFilter, db)

	if filtered, filteredAddresses := db.IsAddressFiltered(); filtered {
		// For redeems, return the filter error so the block processor can
		// trigger a group rollback. The block processor captures all report
		// data before rollback and passes it through ErrFilteredCascadingRedeem.
		if tx.Type() == types.ArbitrumRetryTxType {
			return state.ErrSeqFilter
		}
		// If the STF already handled this tx via the onchain filter mechanism,
		// the filter entry has been cleaned up and we're done.
		var filteredErr *core.ErrFilteredOnChain
		if errors.As(result.Err, &filteredErr) {
			return nil
		}
		f.filteredTxHashes = append(f.filteredTxHashes, tx.Hash())

		txRLP, err := tx.MarshalBinary()
		if err != nil {
			log.Error("error marshalling filtered delayed tx to RLP", "txHash", tx.Hash(), "err", err)
		} else {
			report := addressfilter.FilteredTxReport{
				ID:                uuid.Must(uuid.NewV7()).String(),
				TxHash:            tx.Hash(),
				TxRLP:             txRLP,
				FilteredAddresses: filteredAddresses,
				ChainID:           f.chainID,
				BlockNumber:       header.Number.Uint64(),
				ParentBlockHash:   header.ParentHash,
				PositionInBlock:   uint64(positionInBlock), // #nosec G115
				FilteredAt:        time.Now().UTC(),
				IsDelayed:         true,
				DelayedReportData: &addressfilter.DelayedReportData{InboxRequestId: f.inboxRequestId},
			}
			f.pendingFilteredTxReports = append(f.pendingFilteredTxReports, report)
		}

	}
	return nil
}

func (f *DelayedFilteringSequencingHooks) FilteredTxCount() int {
	return len(f.filteredTxHashes)
}

func (f *DelayedFilteringSequencingHooks) SupportsGroupRollback() bool { return true }

// TxFailed builds a fully populated FilteredTxReport from
// ErrFilteredCascadingRedeem. The block processor captures all needed data
// (originating tx, filtered addresses, block metadata, user tx position)
// before the group rollback and passes it through the error.
func (f *DelayedFilteringSequencingHooks) TxFailed(err error) {
	var cascadingErr *arbos.ErrFilteredCascadingRedeem
	// Non-cascading filtering errors are already reported by PostTxFilter;
	// TxFailed only handles cascading-redeem filtering surfaced via
	// ErrFilteredCascadingRedeem.
	if !errors.As(err, &cascadingErr) {
		return
	}
	originatingTxHash := cascadingErr.OriginatingTx.Hash()
	// The originating tx may already have been flagged by PostTxFilter (e.g. a
	// filtered sender is touched by both the submission and its auto-redeem);
	// don't record the halt hash twice. The report is still emitted below: it
	// may contain filtered addresses found during redeem execution that are
	// not in the submission's report.
	if !slices.Contains(f.filteredTxHashes, originatingTxHash) {
		f.filteredTxHashes = append(f.filteredTxHashes, originatingTxHash)
	}

	txRLP, marshalErr := cascadingErr.OriginatingTx.MarshalBinary()
	if marshalErr != nil {
		log.Error("error marshalling originating tx RLP", "txHash", originatingTxHash, "err", marshalErr)
		return
	}
	report := addressfilter.FilteredTxReport{
		ID:                uuid.Must(uuid.NewV7()).String(),
		TxHash:            originatingTxHash,
		TxRLP:             txRLP,
		FilteredAddresses: cascadingErr.FilteredAddresses,
		ChainID:           f.chainID,
		BlockNumber:       cascadingErr.BlockNumber,
		ParentBlockHash:   cascadingErr.ParentBlockHash,
		PositionInBlock:   uint64(cascadingErr.PositionInBlock), // #nosec G115
		FilteredAt:        time.Now().UTC(),
		IsDelayed:         true,
		DelayedReportData: &addressfilter.DelayedReportData{InboxRequestId: f.inboxRequestId},
	}
	f.pendingFilteredTxReports = append(f.pendingFilteredTxReports, report)
}

// TxAccepted deliberately does NOT broadcast to the transaction feed. A
// delayed block is produced atomically from one inbox message and discarded
// completely if any of its txs is filtered. Its broadcast is handled after block production.
func (f *DelayedFilteringSequencingHooks) TxAccepted(header *types.Header, tx *types.Transaction, receipt *types.Receipt) {
}

func applyEventFilter(ef *eventfilter.EventFilter, db *state.StateDB) {
	if ef == nil {
		return
	}
	logs := db.GetCurrentTxLogs()
	for _, l := range logs {
		for _, touched := range ef.AddressesForFiltering(l.Topics, l.Data, l.Address) {
			db.TouchAddress(&touched)
		}
	}
}

type L1PriceDataOfMsg struct {
	callDataUnits            uint64
	cummulativeCallDataUnits uint64
}

type L1PriceData struct {
	mutex                   sync.RWMutex
	startOfL1PriceDataCache arbutil.MessageIndex
	endOfL1PriceDataCache   arbutil.MessageIndex
	msgToL1PriceData        []L1PriceDataOfMsg
}

type pendingAppendBlock struct {
	block                         *types.Block
	receipts                      types.Receipts
	statedb                       *state.StateDB
	blockCalcTime                 time.Duration
	msgIdx                        arbutil.MessageIndex
	blockBuiltUsingDelayedMessage bool
}

type delayedMsg struct {
	msg    *arbostypes.L1IncomingMessage
	msgIdx uint64
}

// FilteredTxWaitState tracks a halt while waiting for filtered transactions
// to be added to the onchain filter
type FilteredTxWaitState struct {
	TxHashes       []common.Hash
	DelayedMsgIdx  uint64
	FirstSeen      time.Time
	LastLogTime    time.Time
	LastErrLogTime time.Time
	LastFullRetry  time.Time
}

type ExecutionEngine struct {
	stopwaiter.StopWaiter

	bc          *core.BlockChain
	consensus   consensus.FullConsensusClient
	recorder    *BlockRecorder
	tipRecorder *ChainTipBlockRecorder

	createBlocksMutex sync.Mutex

	newBlockNotifier    chan struct{}
	reorgEventsNotifier chan struct{}
	latestBlockMutex    sync.Mutex
	latestBlock         *types.Block
	pendingAppendBlock  *pendingAppendBlock

	nextScheduledVersionCheck time.Time // protected by the createBlocksMutex

	disableStylusCacheMetricsCollection bool

	prefetchBlock bool

	cachedL1PriceData *L1PriceData

	wasmTargets []rawdb.WasmTarget

	syncTillBlock uint64

	exposeMultiGas bool

	runningMaintenance atomic.Bool

	delayedMsgs      containers.Queue[*delayedMsg]
	delayedMsgsMutex sync.Mutex

	addressChecker                 state.AddressChecker
	eventFilter                    *eventfilter.EventFilter
	transactionFiltererRPCClient   *TransactionFiltererRPCClient
	filteringReportRPCClient       *FilteringReportRPCClient
	disableDelayedSequencingFilter bool
	filteredTxFullRetryInterval    time.Duration
	waitingForFilteredTx           *FilteredTxWaitState
	waitingForFilteredTxFeed       changefeed.Feed

	transactionBroadcaster transactionBroadcaster
}

func NewL1PriceData() *L1PriceData {
	return &L1PriceData{
		msgToL1PriceData: []L1PriceDataOfMsg{},
	}
}

func init() {
	for dimension := multigas.ResourceKind(0); dimension < multigas.NumResourceKind; dimension++ {
		metricName := fmt.Sprintf("arb/multigas_used/%v", strings.ToLower(dimension.String()))
		multiGasUsedSinceStartupCounters[dimension] = metrics.NewRegisteredCounter(metricName, nil)
	}
}

func NewExecutionEngine(
	bc *core.BlockChain,
	syncTillBlock uint64,
	exposeMultiGas bool,
	disableDelayedSequencingFilter bool,
	addressChecker state.AddressChecker,
	filteringReportRPCClient *FilteringReportRPCClient,
	filteredTxFullRetryInterval time.Duration,
) *ExecutionEngine {
	return &ExecutionEngine{
		bc:                             bc,
		newBlockNotifier:               make(chan struct{}, 1),
		cachedL1PriceData:              NewL1PriceData(),
		exposeMultiGas:                 exposeMultiGas,
		syncTillBlock:                  syncTillBlock,
		disableDelayedSequencingFilter: disableDelayedSequencingFilter,
		addressChecker:                 addressChecker,
		filteringReportRPCClient:       filteringReportRPCClient,
		filteredTxFullRetryInterval:    filteredTxFullRetryInterval,
	}
}

func (s *ExecutionEngine) GetFilteringReportRPCClient() *FilteringReportRPCClient {
	return s.filteringReportRPCClient
}

func (s *ExecutionEngine) ChainID() *big.Int {
	return s.bc.Config().ChainID
}

func (s *ExecutionEngine) backlogCallDataUnits() uint64 {
	s.cachedL1PriceData.mutex.RLock()
	defer s.cachedL1PriceData.mutex.RUnlock()

	size := len(s.cachedL1PriceData.msgToL1PriceData)
	if size == 0 {
		return 0
	}
	return (s.cachedL1PriceData.msgToL1PriceData[size-1].cummulativeCallDataUnits -
		s.cachedL1PriceData.msgToL1PriceData[0].cummulativeCallDataUnits +
		s.cachedL1PriceData.msgToL1PriceData[0].callDataUnits)
}

func (s *ExecutionEngine) MarkFeedStart(to arbutil.MessageIndex) {
	s.cachedL1PriceData.mutex.Lock()
	defer s.cachedL1PriceData.mutex.Unlock()

	if to < s.cachedL1PriceData.startOfL1PriceDataCache {
		log.Debug("trying to trim older L1 price data cache which doesn't exist anymore")
	} else if to >= s.cachedL1PriceData.endOfL1PriceDataCache {
		s.cachedL1PriceData.startOfL1PriceDataCache = 0
		s.cachedL1PriceData.endOfL1PriceDataCache = 0
		s.cachedL1PriceData.msgToL1PriceData = []L1PriceDataOfMsg{}
	} else {
		newStart := to - s.cachedL1PriceData.startOfL1PriceDataCache + 1
		s.cachedL1PriceData.msgToL1PriceData = s.cachedL1PriceData.msgToL1PriceData[newStart:]
		s.cachedL1PriceData.startOfL1PriceDataCache = to + 1
	}
}

func PopulateStylusTargetCache(targetConfig *programs.StylusTargetConfig) error {
	localTarget := rawdb.LocalTarget()
	targets := targetConfig.WasmTargets()
	var nativeSet bool
	for _, target := range targets {
		var effectiveStylusTarget string
		switch target {
		case rawdb.TargetWavm:
			// skip wavm target
			continue
		case rawdb.TargetArm64:
			effectiveStylusTarget = targetConfig.Arm64
		case rawdb.TargetAmd64:
			effectiveStylusTarget = targetConfig.Amd64
		case rawdb.TargetHost:
			effectiveStylusTarget = targetConfig.Host
		default:
			return fmt.Errorf("unsupported stylus target: %v", target)
		}
		isNative := target == localTarget
		// Register both cranelift and non-cranelift variants so that
		// compileNative can look up either name in the Rust target cache.
		if craneliftTarget, err := rawdb.CraneliftTarget(target); err == nil {
			if err := programs.SetTarget(craneliftTarget, effectiveStylusTarget, isNative); err != nil {
				return fmt.Errorf("failed to set stylus cranelift target: %w", err)
			}
		}
		if err := programs.SetTarget(target, effectiveStylusTarget, isNative); err != nil {
			return fmt.Errorf("failed to set stylus target: %w", err)
		}
		nativeSet = nativeSet || isNative
	}
	if !nativeSet {
		return fmt.Errorf("local target %v missing in list of archs %v", localTarget, targets)
	}
	return nil
}

func (s *ExecutionEngine) Initialize(rustCacheCapacityMB uint32, targetConfig *programs.StylusTargetConfig) error {
	if rustCacheCapacityMB != 0 {
		programs.SetWasmLruCacheCapacity(arbmath.SaturatingUMul(uint64(rustCacheCapacityMB), 1024*1024))
	}
	if err := PopulateStylusTargetCache(targetConfig); err != nil {
		return fmt.Errorf("error populating stylus target cache: %w", err)
	}
	s.wasmTargets = targetConfig.WasmTargets()
	programs.SetAllowFallback(targetConfig.AllowFallback)
	s.bc.CodeDB().SetArbNodeConfig(targetConfig)
	// Establishes the baseline for doubleNativeStackSize (overflow recovery).
	programs.SetInitialNativeStackSize(targetConfig.NativeStackSize)
	return nil
}

func (s *ExecutionEngine) SetRecorder(recorder *BlockRecorder) {
	if s.Started() {
		panic("trying to set recorder after start")
	}
	if s.recorder != nil {
		panic("trying to set recorder policy when already set")
	}
	s.recorder = recorder
}

func (s *ExecutionEngine) SetTipRecorder(recorder *ChainTipBlockRecorder) {
	if s.Started() {
		panic("trying to set tip recorder after start")
	}
	if s.tipRecorder != nil {
		panic("trying to set tip recorder when already set")
	}
	s.tipRecorder = recorder
}

func (s *ExecutionEngine) SetReorgEventsNotifier(reorgEventsNotifier chan struct{}) {
	if s.Started() {
		panic("trying to set reorg events notifier after start")
	}
	if s.reorgEventsNotifier != nil {
		panic("trying to set reorg events notifier when already set")
	}
	s.reorgEventsNotifier = reorgEventsNotifier
}

func (s *ExecutionEngine) DisableStylusCacheMetricsCollection() {
	if s.Started() {
		panic("trying to disable stylus cache metrics collection after start")
	}
	if s.disableStylusCacheMetricsCollection {
		panic("trying to disable stylus cache metrics collection when already set")
	}
	s.disableStylusCacheMetricsCollection = true
}

func (s *ExecutionEngine) EnablePrefetchBlock() {
	if s.Started() {
		panic("trying to enable prefetch block after start")
	}
	if s.prefetchBlock {
		panic("trying to enable prefetch block when already set")
	}
	s.prefetchBlock = true
}

func (s *ExecutionEngine) SetConsensus(consensus consensus.FullConsensusClient) {
	if s.Started() {
		panic("trying to set transaction consensus after start")
	}
	if s.consensus != nil {
		panic("trying to set transaction consensus when already set")
	}
	s.consensus = consensus
}

func (s *ExecutionEngine) BlockMetadataAtMessageIndex(ctx context.Context, msgIdx arbutil.MessageIndex) (common.BlockMetadata, error) {
	if s.consensus != nil {
		return s.consensus.BlockMetadataAtMessageIndex(msgIdx).Await(ctx)
	}
	return nil, errors.New("FullConsensusClient is not accessible to execution")
}

func (s *ExecutionEngine) GetBatchFetcher() consensus.BatchFetcher {
	return s.consensus
}

func (s *ExecutionEngine) EnqueueDelayedMessages(msgs []*arbostypes.L1IncomingMessage, firstMsgIdx uint64) {
	s.delayedMsgsMutex.Lock()
	defer s.delayedMsgsMutex.Unlock()

	// No lock spans the consensus node's read of the next delayed message number
	// and this call, so a batch may arrive misaligned after the queue changed
	// (concurrent enqueue, Reorg, or error reset) and must not be pushed as-is.
	expectedMsgIdx, err := s.nextDelayedMessageNumberWithMutex()
	if err != nil {
		log.Error("dropping delayed messages: failed to get next delayed message number", "err", err)
		return
	}

	if firstMsgIdx > expectedMsgIdx {
		log.Warn("dropping delayed messages enqueued past the expected index", "firstMsgIdx", firstMsgIdx, "expectedMsgIdx", expectedMsgIdx)
		return
	}
	if skip := expectedMsgIdx - firstMsgIdx; skip > 0 {
		// The delayed inbox is append-only and accumulator-checked before every
		// enqueue, so overlapping entries are identical to what is already
		// queued or sequenced; drop them.
		if skip >= uint64(len(msgs)) {
			return
		}
		msgs = msgs[skip:]
	}
	for i, msg := range msgs {
		s.delayedMsgs.Push(&delayedMsg{
			msg:    msg,
			msgIdx: expectedMsgIdx + uint64(i),
		})
	}
}

func (s *ExecutionEngine) Reorg(msgIdxOfFirstMsgToAdd arbutil.MessageIndex, newMessages []arbostypes.MessageWithMetadataAndBlockInfo) ([]*execution.MessageResult, error) {
	if msgIdxOfFirstMsgToAdd == 0 {
		return nil, errors.New("cannot reorg out genesis")
	}

	// Clears delayedMsgs to remove any possible inconsistencies due to the reorg.
	// delayedMsgs will eventually be filled again by Consensus.
	s.delayedMsgsMutex.Lock()
	defer s.delayedMsgsMutex.Unlock()
	s.delayedMsgs = containers.Queue[*delayedMsg]{}
	// Drop any filtered-tx wait tied to the discarded queue so a stale halt
	// cannot gate an unrelated new head message.
	s.dropFilteredTxWaitState()

	s.createBlocksMutex.Lock()
	defer s.createBlocksMutex.Unlock()

	lastBlockNumToKeep := s.MessageIndexToBlockNumber(msgIdxOfFirstMsgToAdd - 1)
	// We can safely cast lastBlockNumToKeep to a uint64 as it comes from MessageIndexToBlockNumber
	lastBlockToKeep := s.bc.GetBlockByNumber(uint64(lastBlockNumToKeep))
	if lastBlockToKeep == nil {
		log.Warn("reorg target block not found", "block", lastBlockNumToKeep)
		return nil, nil
	}

	currentSafeBlock := s.bc.CurrentSafeBlock()
	if currentSafeBlock != nil && lastBlockToKeep.Number().Cmp(currentSafeBlock.Number) < 0 {
		log.Warn("reorg target block is below safe block", "lastBlockNumToKeep", lastBlockNumToKeep, "currentSafeBlock", currentSafeBlock.Number)
		s.bc.SetSafe(nil)
	}
	currentFinalBlock := s.bc.CurrentFinalBlock()
	if currentFinalBlock != nil && lastBlockToKeep.Number().Cmp(currentFinalBlock.Number) < 0 {
		log.Warn("reorg target block is below final block", "lastBlockNumToKeep", lastBlockNumToKeep, "currentFinalBlock", currentFinalBlock.Number)
		s.bc.SetFinalized(nil)
	}

	tag := core.NewMessageCommitContext(nil).WasmCacheTag() // we don't pass any targets, we just want the tag
	// reorg Rust-side VM state
	C.stylus_reorg_vm(C.uint64_t(lastBlockNumToKeep), C.uint32_t(tag))

	err := s.bc.ReorgToOldBlock(lastBlockToKeep)
	if err != nil {
		return nil, err
	}

	if s.reorgEventsNotifier != nil {
		select {
		case s.reorgEventsNotifier <- struct{}{}:
		default:
		}
	}

	newMessagesResults := make([]*execution.MessageResult, 0, len(newMessages))
	for i := range newMessages {
		var msgForPrefetch *arbostypes.MessageWithMetadata
		if i < len(newMessages)-1 {
			msgForPrefetch = &newMessages[i+1].MessageWithMeta
		}
		nextMsgIdx := msgIdxOfFirstMsgToAdd + arbutil.MessageIndex(i)
		msgResult, err := s.digestMessageWithBlockMutex(nextMsgIdx, &newMessages[i].MessageWithMeta, msgForPrefetch)
		if err != nil {
			return nil, err
		}
		newMessagesResults = append(newMessagesResults, msgResult)
	}
	if s.recorder != nil {
		s.recorder.ReorgTo(lastBlockToKeep.Header())
	}
	return newMessagesResults, nil
}

func (s *ExecutionEngine) getCurrentHeader() (*types.Header, error) {
	currentBlock := s.bc.CurrentBlock()
	if currentBlock == nil {
		return nil, errors.New("failed to get current block")
	}
	return currentBlock, nil
}

func (s *ExecutionEngine) HeadMessageIndex() (arbutil.MessageIndex, error) {
	currentHeader, err := s.getCurrentHeader()
	if err != nil {
		return 0, err
	}
	return s.BlockNumberToMessageIndex(currentHeader.Number.Uint64())
}

func (s *ExecutionEngine) HeadMessageIndexSync(t *testing.T) (arbutil.MessageIndex, error) {
	s.createBlocksMutex.Lock()
	defer s.createBlocksMutex.Unlock()
	return s.HeadMessageIndex()
}

func (s *ExecutionEngine) NextDelayedMessageNumber() (uint64, error) {
	s.delayedMsgsMutex.Lock()
	defer s.delayedMsgsMutex.Unlock()
	return s.nextDelayedMessageNumberWithMutex()
}

// must hold delayedMsgsMutex
func (s *ExecutionEngine) nextDelayedMessageNumberWithMutex() (uint64, error) {
	lastDelayedMsg := s.delayedMsgs.Tail()
	if lastDelayedMsg != nil {
		return lastDelayedMsg.msgIdx + 1, nil
	}

	currentHeader, err := s.getCurrentHeader()
	if err != nil {
		return 0, err
	}
	return currentHeader.Nonce.Uint64(), nil
}

func (s *ExecutionEngine) blockCreationStopped() bool {
	return s.syncTillBlock > 0 && s.latestBlock != nil && s.latestBlock.NumberU64() >= s.syncTillBlock
}

func (s *ExecutionEngine) ResequenceReorgedMessage(msg *arbostypes.MessageWithMetadata) (*execution.SequencedMsg, error) {
	if s.blockCreationStopped() {
		return nil, execution.ExecutionEngineBlockCreationStopped
	}
	s.createBlocksMutex.Lock()
	defer s.createBlocksMutex.Unlock()

	lastBlockHeader, err := s.getCurrentHeader()
	if err != nil {
		return nil, fmt.Errorf("failed to get current block header: %w", err)
	}

	nextDelayedMsgIdx := lastBlockHeader.Nonce.Uint64()

	// Check if the message is non-nil just to be safe
	if msg == nil || msg.Message == nil || msg.Message.Header == nil {
		return nil, nil
	}
	header := msg.Message.Header
	if header.RequestId != nil {
		delayedMsgIdx := header.RequestId.Big().Uint64()
		if delayedMsgIdx != nextDelayedMsgIdx {
			log.Info("not resequencing delayed message due to unexpected index", "expected", nextDelayedMsgIdx, "found", delayedMsgIdx)
			return nil, nil
		}
		sequencedMsg, err := s.sequenceDelayedMessageWithBlockMutex(msg.Message, delayedMsgIdx)
		if err != nil {
			log.Error("failed to re-sequence old delayed message removed by reorg", "err", err)
			return nil, nil
		}
		return sequencedMsg, nil
	}
	if header.Kind != arbostypes.L1MessageType_L2Message || header.Poster != l1pricing.BatchPosterAddress {
		// This shouldn't exist?
		log.Warn("skipping non-standard sequencer message found from reorg", "header", header)
		return nil, nil
	}
	lastArbosVersion := types.DeserializeHeaderExtraInformation(lastBlockHeader).ArbOSFormatVersion
	txes, _, err := arbos.ParseL2Transactions(msg.Message, s.bc.Config().ChainID, lastArbosVersion)
	if err != nil {
		log.Warn("failed to parse sequencer message found from reorg", "err", err)
		return nil, nil
	}
	hooks := MakeResequencingHooks(txes, s.transactionBroadcaster)
	sequencedMsg, _, err := s.sequenceTransactionsWithBlockMutex(msg.Message.Header, hooks)
	if err != nil {
		return nil, fmt.Errorf("failed to re-sequence old sequencer message removed by reorg: %w", err)
	}
	return sequencedMsg, nil
}

func (s *ExecutionEngine) SequenceTransactions(header *arbostypes.L1IncomingMessageHeader, hooks BlockSequencingHooks) (*execution.SequencedMsg, *types.Block, error) {
	s.createBlocksMutex.Lock()
	defer s.createBlocksMutex.Unlock()
	return s.sequenceTransactionsWithBlockMutex(header, hooks)
}

// SequenceTransactionsWithProfiling runs SequenceTransactions with tracing and
// CPU profiling enabled. If the block creation takes longer than 2 seconds, it
// keeps both and prints out filenames in an error log line.
func (s *ExecutionEngine) SequenceTransactionsWithProfiling(header *arbostypes.L1IncomingMessageHeader, hooks BlockSequencingHooks) (*execution.SequencedMsg, *types.Block, error) {
	pprofBuf, traceBuf := bytes.NewBuffer(nil), bytes.NewBuffer(nil)
	if err := pprof.StartCPUProfile(pprofBuf); err != nil {
		log.Error("Starting CPU profiling", "error", err)
	}
	if err := trace.Start(traceBuf); err != nil {
		log.Error("Starting tracing", "error", err)
	}
	start := time.Now()
	sequencedMsg, res, err := s.SequenceTransactions(header, hooks)
	elapsed := time.Since(start)
	pprof.StopCPUProfile()
	trace.Stop()
	if elapsed > 2*time.Second {
		writeAndLog(pprofBuf, traceBuf)
	}
	return sequencedMsg, res, err
}

func writeAndLog(pprof, trace *bytes.Buffer) {
	id := uuid.NewString()
	pprofFile := path.Join(os.TempDir(), id+".pprof")
	if err := os.WriteFile(pprofFile, pprof.Bytes(), 0o600); err != nil {
		log.Error("Creating temporary file for pprof", "fileName", pprofFile, "error", err)
		return
	}
	traceFile := path.Join(os.TempDir(), id+".trace")
	if err := os.WriteFile(traceFile, trace.Bytes(), 0o600); err != nil {
		log.Error("Creating temporary file for trace", "fileName", traceFile, "error", err)
		return
	}
	log.Info("Transactions sequencing took longer than 2 seconds, created pprof and trace files", "pprof", pprofFile, "traceFile", traceFile)
}

func (s *ExecutionEngine) AppendLastSequencedBlock() error {
	s.createBlocksMutex.Lock()
	defer s.createBlocksMutex.Unlock()

	if s.pendingAppendBlock == nil {
		return errors.New("no last sequenced block info")
	}
	pending := s.pendingAppendBlock
	s.pendingAppendBlock = nil

	err := s.appendBlock(
		pending.block,
		pending.statedb,
		pending.receipts,
		pending.blockCalcTime,
	)
	if err != nil {
		return err
	}
	s.cacheL1PriceDataOfMsg(
		pending.msgIdx,
		pending.block,
		pending.blockBuiltUsingDelayedMessage,
	)

	return nil
}

func (s *ExecutionEngine) sequenceTransactionsWithBlockMutex(header *arbostypes.L1IncomingMessageHeader, hooks BlockSequencingHooks) (*execution.SequencedMsg, *types.Block, error) {
	lastBlockHeader, err := s.getCurrentHeader()
	if err != nil {
		return nil, nil, err
	}

	session, err := s.beginTipRecording(lastBlockHeader, core.NewMessageSequencingContext(s.wasmTargets), s.tipRecorder != nil)
	if err != nil {
		return nil, nil, err
	}
	statedb := session.statedb
	lastBlock := s.bc.GetBlock(lastBlockHeader.Hash(), lastBlockHeader.Number.Uint64())
	if lastBlock == nil {
		return nil, nil, errors.New("can't find block for current header")
	}
	var witness *stateless.Witness
	if s.bc.StatelessSelfValidation() {
		witness, err = stateless.NewWitness(lastBlock.Header(), s.bc, s.bc.EnableWitnessStats())
		if err != nil {
			return nil, nil, err
		}
	}
	statedb.StartPrefetcher("Sequencer", witness)
	defer statedb.StopPrefetcher()
	delayedMessagesRead := lastBlockHeader.Nonce.Uint64()

	startTime := time.Now()
	block, statedb, receipts, err := arbos.ProduceBlockAdvanced(
		header,
		delayedMessagesRead,
		lastBlockHeader,
		statedb,
		session.chainContext,
		hooks,
		false,
		session.runCtx,
		s.exposeMultiGas,
		s.addressChecker,
	)
	if err != nil {
		return nil, nil, err
	}
	blockCalcTime := time.Since(startTime)
	blockExecutionTimer.Update(blockCalcTime.Nanoseconds())

	if len(receipts) == 0 {
		return nil, nil, nil
	}

	sequencedTxes := hooks.SequencedTxes()
	for _, res := range sequencedTxes {
		// This is not supposed to happen, if so we have a bug
		if errors.Is(res.Err, txNotFinalized) {
			return nil, nil, fmt.Errorf("block processor never reported tx %s's result", res.Tx.Hash())
		}
	}
	allTxsErrored := !slices.ContainsFunc(sequencedTxes, func(res TxResult) bool { return res.Err == nil })
	if allTxsErrored {
		return nil, nil, nil
	}

	msg, err := MessageFromTxes(header, sequencedTxes)
	if err != nil {
		return nil, nil, err
	}

	msgIdx, err := s.BlockNumberToMessageIndex(lastBlockHeader.Number.Uint64() + 1)
	if err != nil {
		return nil, nil, err
	}

	msgWithMeta := arbostypes.MessageWithMetadata{
		Message:             msg,
		DelayedMessagesRead: delayedMessagesRead,
	}
	msgResult, err := s.resultFromHeader(block.Header())
	if err != nil {
		return nil, nil, err
	}

	// Persist the chain-tip recording before the message is handed to
	// consensus and before the block is appended, so the recording is durable
	// by the time the chain is.
	if err := s.finishTipRecording(session, block, statedb); err != nil {
		return nil, nil, err
	}

	s.pendingAppendBlock = &pendingAppendBlock{
		block:                         block,
		receipts:                      receipts,
		statedb:                       statedb,
		blockCalcTime:                 blockCalcTime,
		msgIdx:                        msgIdx,
		blockBuiltUsingDelayedMessage: false,
	}

	blockMetadata := blockMetadataFromSequencedTxes(block, sequencedTxes)
	sequencedMsg := &execution.SequencedMsg{
		MsgIdx:        msgIdx,
		MsgWithMeta:   msgWithMeta,
		MsgResult:     msgResult,
		BlockMetadata: blockMetadata,
	}

	return sequencedMsg, block, nil
}

func (s *ExecutionEngine) hasPendingDelayedMsgs() bool {
	s.delayedMsgsMutex.Lock()
	defer s.delayedMsgsMutex.Unlock()
	return s.delayedMsgs.Len() > 0
}

func (s *ExecutionEngine) popSequencedDelayedMessage() {
	s.delayedMsgsMutex.Lock()
	defer s.delayedMsgsMutex.Unlock()
	s.delayedMsgs.Pop()
	s.clearFilteredTxWaitState()
}

func (s *ExecutionEngine) SequenceDelayedMessage() (*execution.SequencedMsg, error) {
	s.delayedMsgsMutex.Lock()
	defer s.delayedMsgsMutex.Unlock()
	if s.delayedMsgs.Len() == 0 {
		return nil, nil
	}

	if !s.shouldAttemptWhileWaitingForFilteredTx() {
		return nil, nil
	}

	delayedMsgToSequence := s.delayedMsgs.Peek()

	s.createBlocksMutex.Lock()
	defer s.createBlocksMutex.Unlock()

	sequencedMsg, err := s.sequenceDelayedMessageWithBlockMutex(delayedMsgToSequence.msg, delayedMsgToSequence.msgIdx)
	if err != nil {
		var filteredErr *ErrFilteredDelayedMessage
		if errors.As(err, &filteredErr) {
			s.handleFilteredDelayedMessage(filteredErr)
			// Halt without propagating the error - will retry on next interval.
			return nil, nil
		}

		if errors.Is(err, execution.ExecutionEngineBlockCreationStopped) {
			log.Debug("delayed sequencing halted: execution engine stopped block creation")
			return nil, err
		}

		// Unexpected error occurred.
		// Clears delayedMsgs to remove any possible inconsistencies.
		// delayedMsgs will eventually be filled again by Consensus.
		log.Error("unexpected error sequencing delayed message, resetting delayed queue", "delayedMsgIdx", delayedMsgToSequence.msgIdx, "err", err)
		s.delayedMsgs = containers.Queue[*delayedMsg]{}
		// Drop any filtered-tx wait tied to the discarded queue so a stale halt
		// cannot gate an unrelated new head message.
		s.dropFilteredTxWaitState()
		return nil, err
	}

	return sequencedMsg, nil
}

func (s *ExecutionEngine) shouldAttemptWhileWaitingForFilteredTx() bool {
	if s.waitingForFilteredTx == nil {
		return true
	}

	now := time.Now()
	waitDuration := now.Sub(s.waitingForFilteredTx.FirstSeen)
	if now.Sub(s.waitingForFilteredTx.LastLogTime) >= filteredTxLogInterval {
		logLevel := log.Warn
		if waitDuration > 1*time.Hour {
			logLevel = log.Error
		}
		logLevel("DelayedSequencer halted on filtered tx - waiting for tx hashes to be added to onchain filter",
			"txHashes", s.waitingForFilteredTx.TxHashes,
			"delayedMsgIdx", s.waitingForFilteredTx.DelayedMsgIdx,
			"waitingSince", s.waitingForFilteredTx.FirstSeen)
		s.waitingForFilteredTx.LastLogTime = now
	}

	// Periodically attempt full re-execution even if the tx hashes aren't in the
	// onchain filter yet. The filtered address set may have changed since the
	// last attempt, which could allow the tx to succeed without needing bypass.
	if time.Since(s.waitingForFilteredTx.LastFullRetry) >= s.filteredTxFullRetryInterval {
		return true
	}

	// Fast-path: only attempt if all filtered tx hashes are now in the onchain filter.
	for _, txHash := range s.waitingForFilteredTx.TxHashes {
		isInFilter, err := s.isTxHashInOnchainFilter(txHash)
		if err != nil {
			if now.Sub(s.waitingForFilteredTx.LastErrLogTime) >= filteredTxLogInterval {
				log.Error("error checking onchain filter", "err", err, "txHash", txHash,
					"delayedMsgIdx", s.waitingForFilteredTx.DelayedMsgIdx,
					"waitingSince", s.waitingForFilteredTx.FirstSeen)
				s.waitingForFilteredTx.LastErrLogTime = now
			}
			return false
		}
		if !isInFilter {
			return false
		}
	}
	return true
}

func (s *ExecutionEngine) handleFilteredDelayedMessage(filteredErr *ErrFilteredDelayedMessage) {
	now := time.Now()
	if s.waitingForFilteredTx == nil {
		// First time hitting filtered tx(es) - log and set waiting state.
		log.Info("Delayed message filtered - HALTING delayed sequencing",
			"txHashes", filteredErr.TxHashes,
			"delayedMsgIdx", filteredErr.DelayedMsgIdx)
		s.waitingForFilteredTx = &FilteredTxWaitState{
			TxHashes:      filteredErr.TxHashes,
			DelayedMsgIdx: filteredErr.DelayedMsgIdx,
			FirstSeen:     now,
			LastLogTime:   now,
			LastFullRetry: now,
		}
		s.waitingForFilteredTxFeed.Notify()
		return
	}
	s.waitingForFilteredTx.TxHashes = filteredErr.TxHashes
	s.waitingForFilteredTx.LastFullRetry = now
	s.waitingForFilteredTxFeed.Notify()
}

func (s *ExecutionEngine) clearFilteredTxWaitState() {
	if s.waitingForFilteredTx == nil {
		return
	}
	log.Info("Filtered tx resolved - resuming delayed sequencing",
		"txHashes", s.waitingForFilteredTx.TxHashes,
		"delayedMsgIdx", s.waitingForFilteredTx.DelayedMsgIdx,
		"waitedFor", time.Since(s.waitingForFilteredTx.FirstSeen))
	s.dropFilteredTxWaitState()
}

// dropFilteredTxWaitState clears the wait without the resume log, since a queue
// reset discards the halted message rather than resolving it.
func (s *ExecutionEngine) dropFilteredTxWaitState() {
	if s.waitingForFilteredTx == nil {
		return
	}
	s.waitingForFilteredTx = nil
	s.waitingForFilteredTxFeed.Notify()
	delayedSequencerFilteredTxWaitSeconds.Update(0)
}

// updateFilteredTxWaitMetric reports 0 when the node isn't sequencing, because
// an inactive sequencer isn't enforcing its halt.
func (s *ExecutionEngine) updateFilteredTxWaitMetric(sequencing bool) {
	s.delayedMsgsMutex.Lock()
	defer s.delayedMsgsMutex.Unlock()
	if !sequencing || s.waitingForFilteredTx == nil {
		delayedSequencerFilteredTxWaitSeconds.Update(0)
		return
	}
	delayedSequencerFilteredTxWaitSeconds.Update(int64(time.Since(s.waitingForFilteredTx.FirstSeen).Seconds()))
}

func (s *ExecutionEngine) sequenceDelayedMessageWithBlockMutex(message *arbostypes.L1IncomingMessage, delayedMsgIdx uint64) (*execution.SequencedMsg, error) {
	if s.blockCreationStopped() {
		return nil, execution.ExecutionEngineBlockCreationStopped
	}
	currentHeader, err := s.getCurrentHeader()
	if err != nil {
		return nil, err
	}

	expectedDelayedMsgIdx := currentHeader.Nonce.Uint64()

	msgIdx, err := s.BlockNumberToMessageIndex(currentHeader.Number.Uint64() + 1)
	if err != nil {
		return nil, err
	}

	if expectedDelayedMsgIdx != delayedMsgIdx {
		return nil, fmt.Errorf("wrong delayed message sequenced got %d expected %d", delayedMsgIdx, expectedDelayedMsgIdx)
	}

	messageWithMeta := arbostypes.MessageWithMetadata{
		Message:             message,
		DelayedMessagesRead: delayedMsgIdx + 1,
	}

	startTime := time.Now()
	block, statedb, receipts, err := s.createBlockFromNextMessage(&messageWithMeta, false, true)
	if err != nil {
		return nil, err
	}
	blockCalcTime := time.Since(startTime)
	blockExecutionTimer.Update(blockCalcTime.Nanoseconds())

	msgResult, err := s.resultFromHeader(block.Header())
	if err != nil {
		return nil, err
	}

	s.pendingAppendBlock = &pendingAppendBlock{
		block:                         block,
		receipts:                      receipts,
		statedb:                       statedb,
		blockCalcTime:                 blockCalcTime,
		msgIdx:                        msgIdx,
		blockBuiltUsingDelayedMessage: true,
	}

	sequencedMsg := &execution.SequencedMsg{
		MsgIdx:        msgIdx,
		MsgWithMeta:   messageWithMeta,
		MsgResult:     msgResult,
		BlockMetadata: emptyBlockMetadata(block),
	}

	return sequencedMsg, nil
}

func (s *ExecutionEngine) GetGenesisBlockNumber() uint64 {
	return s.bc.Config().ArbitrumChainParams.GenesisBlockNum
}

func (s *ExecutionEngine) BlockNumberToMessageIndex(blockNum uint64) (arbutil.MessageIndex, error) {
	genesis := s.GetGenesisBlockNumber()
	if blockNum < genesis {
		return 0, fmt.Errorf("%w: blockNum %d < genesis %d", BlockNumBeforeGenesis, blockNum, genesis)
	}
	return arbutil.MessageIndex(blockNum - genesis), nil
}

func (s *ExecutionEngine) MessageIndexToBlockNumber(msgIdx arbutil.MessageIndex) uint64 {
	return uint64(msgIdx) + s.GetGenesisBlockNumber()
}

func (s *ExecutionEngine) broadcastBlockTxs(block *types.Block, receipts types.Receipts) {
	if s.transactionBroadcaster == nil {
		return
	}
	header := block.Header()

	for i, tx := range block.Transactions() {
		msg, err := transactionfeed.BuildFeedMessage(header, tx, receipts[i], 0)
		if err != nil {
			log.Error("Transaction feed: failed to build message", "block", header.Number, "err", err)
			continue
		}
		s.transactionBroadcaster.BroadcastTransaction(msg)
	}
}

// must hold createBlockMutex
//
// isDelayedSequencing indicates the sequencer is actively building a block from
// a delayed-inbox message (called by sequenceDelayedMessageWithBlockMutex).
// Regular live sequencing of directly-received L2 transactions (which happens
// in sequenceTransactionsWithBlockMutex) does not go through this function.
func (s *ExecutionEngine) createBlockFromNextMessage(msg *arbostypes.MessageWithMetadata, isMsgForPrefetch bool, isDelayedSequencing bool) (*types.Block, *state.StateDB, types.Receipts, error) {
	currentHeader := s.bc.CurrentBlock()
	if currentHeader == nil {
		return nil, nil, nil, errors.New("failed to get current block header")
	}

	currentBlock := s.bc.GetBlock(currentHeader.Hash(), currentHeader.Number.Uint64())
	if currentBlock == nil {
		return nil, nil, nil, errors.New("can't find block for current header")
	}

	err := s.bc.RecoverState(s.GetContext(), currentBlock)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to recover block %v state: %w", currentBlock.Number(), err)
	}

	var runCtx *core.MessageRunContext
	switch {
	case isDelayedSequencing:
		runCtx = core.NewMessageDelayedSequencingContext(s.wasmTargets)
	case isMsgForPrefetch:
		runCtx = core.NewMessagePrefetchContext()
	default:
		runCtx = core.NewMessageCommitContext(s.wasmTargets)
	}

	session, err := s.beginTipRecording(currentHeader, runCtx, s.tipRecorder != nil && !isMsgForPrefetch)
	if err != nil {
		return nil, nil, nil, err
	}
	statedb := session.statedb
	chainContext := session.chainContext
	runCtx = session.runCtx

	var witness *stateless.Witness
	if s.bc.StatelessSelfValidation() {
		witness, err = stateless.NewWitness(currentBlock.Header(), s.bc, s.bc.EnableWitnessStats())
		if err != nil {
			return nil, nil, nil, err
		}
	}
	statedb.StartPrefetcher("TransactionStreamer", witness)
	defer statedb.StopPrefetcher()

	// For delayed message sequencing, we use DelayedFilteringSequencingHooks which can
	// halt on filtered addresses. This duplicates logic from arbos.ProduceBlock but with
	// different hooks, and we need access to filteringHooks.FilteredTxHash to report
	// which tx caused the halt.
	if !s.disableDelayedSequencingFilter && isDelayedSequencing {
		chainConfig := s.bc.Config()
		currentArbosVersion := types.DeserializeHeaderExtraInformation(currentHeader).ArbOSFormatVersion
		txes, buildBlockOnError, err := arbos.ParseL2Transactions(msg.Message, chainConfig.ChainID, currentArbosVersion)
		if err != nil {
			if !buildBlockOnError {
				return nil, nil, nil, fmt.Errorf("error parsing transactions, not building block: %w", err)
			}
			log.Warn("error parsing incoming message for filtering", "err", err)
			txes = types.Transactions{}
		}
		var inboxRequestId common.Hash
		if msg.Message.Header.RequestId != nil {
			inboxRequestId = *msg.Message.Header.RequestId
		}
		filteringHooks := NewDelayedFilteringSequencingHooks(txes, s.eventFilter, inboxRequestId, chainConfig.ChainID.Uint64())

		block, statedb, receipts, err := arbos.ProduceBlockAdvanced(
			msg.Message.Header,
			msg.DelayedMessagesRead,
			currentHeader,
			statedb,
			chainContext,
			filteringHooks,
			isMsgForPrefetch,
			runCtx,
			s.exposeMultiGas,
			s.addressChecker,
		)
		if err != nil {
			return nil, nil, nil, err
		}
		// Check if any txs touched filtered addresses but are not in the onchain filter
		if filteringHooks.FilteredTxCount() > 0 {
			if s.transactionFiltererRPCClient != nil {
				filteredTxHashes := filteringHooks.filteredTxHashes
				s.LaunchThread(func(ctx context.Context) {
					for _, filteredTxHash := range filteredTxHashes {
						_, err := s.transactionFiltererRPCClient.Filter(filteredTxHash).Await(ctx)
						if err != nil {
							log.Error("error reporting filtered tx to transaction-filterer", "filteredTxHash", filteredTxHash, "err", err)
						}
					}
				})
			}

			// Report structured reports to filtering-report service (non-blocking)
			if s.filteringReportRPCClient != nil && len(filteringHooks.pendingFilteredTxReports) > 0 {
				reports := filteringHooks.pendingFilteredTxReports
				s.LaunchThread(func(ctx context.Context) {
					if _, err := s.filteringReportRPCClient.ReportFilteredTransactions(ReportProducerSequencer, reports).Await(ctx); err != nil {
						log.Error("error reporting filtered delayed txs to filtering-report", "count", len(reports), "err", err)
					}
				})
			}

			return nil, nil, nil, &ErrFilteredDelayedMessage{
				TxHashes:      filteringHooks.filteredTxHashes,
				DelayedMsgIdx: msg.DelayedMessagesRead - 1,
			}
		}

		if err := s.finishTipRecording(session, block, statedb); err != nil {
			return nil, nil, nil, err
		}
		s.broadcastBlockTxs(block, receipts)
		return block, statedb, receipts, nil
	}

	block, statedb, receipts, err := arbos.ProduceBlock(
		msg.Message,
		msg.DelayedMessagesRead,
		currentHeader,
		statedb,
		chainContext,
		isMsgForPrefetch,
		runCtx,
		s.exposeMultiGas,
	)
	if err != nil {
		return nil, nil, nil, err
	}

	if err := s.finishTipRecording(session, block, statedb); err != nil {
		return nil, nil, nil, err
	}
	if isDelayedSequencing {
		s.broadcastBlockTxs(block, receipts)
	}
	return block, statedb, receipts, nil
}

// tipRecordingSession carries the pieces wiring one block production run for
// chain-tip recording. When recording is off it degrades to the plain statedb
// and chain context, and finishTipRecording is a no-op.
type tipRecordingSession struct {
	statedb      *state.StateDB
	chainContext core.ChainContext
	runCtx       *core.MessageRunContext

	recordingStateDatabase *arbitrum.TipRecordingStateDatabase
	recordingChainContext  *arbitrum.RecordingChainContext
}

func (s *ExecutionEngine) beginTipRecording(parentHeader *types.Header, runCtx *core.MessageRunContext, recordAtTip bool) (*tipRecordingSession, error) {
	if !recordAtTip {
		statedb, err := s.bc.StateAt(parentHeader)
		if err != nil {
			return nil, err
		}
		return &tipRecordingSession{statedb: statedb, chainContext: s.bc, runCtx: runCtx}, nil
	}
	stateDatabase := state.NewMPTDatabase(s.bc.TrieDB(), s.bc.CodeDB()).WithSnapshot(s.bc.Snapshots())
	recordingStateDatabase := arbitrum.NewTipRecordingStateDatabase(stateDatabase)
	recordingChainContext := arbitrum.NewRecordingChainContext(s.bc, parentHeader)
	statedb, err := state.NewRecording(parentHeader.Root, recordingStateDatabase)
	if err != nil {
		return nil, err
	}
	statedb.StartRecording()
	if err := recordReplayInitialStatePreimages(statedb, s.bc.Config()); err != nil {
		return nil, err
	}
	return &tipRecordingSession{
		statedb:                statedb,
		chainContext:           recordingChainContext,
		runCtx:                 core.NewTipRecordingContext(runCtx),
		recordingStateDatabase: recordingStateDatabase,
		recordingChainContext:  recordingChainContext,
	}, nil
}

// finishTipRecording persists the chain-tip recording for the produced block,
// using the statedb returned by block production, which may be a checkpoint
// copy of the session's. Sessions that are not recording are a no-op.
func (s *ExecutionEngine) finishTipRecording(session *tipRecordingSession, block *types.Block, statedb *state.StateDB) error {
	if session == nil || session.recordingStateDatabase == nil || block == nil || statedb == nil || s.tipRecorder == nil {
		return nil
	}
	// Persist before consensus/block side effects so write failures can abort cleanly.
	session.recordingStateDatabase.StopRecording()
	preimages := session.recordingStateDatabase.Preimages()
	// StateDB owns VM SHA3 preimages and ArbOS preimages added during finalization.
	for hash, preimage := range statedb.Preimages() {
		preimages[hash] = preimage
	}
	return s.tipRecorder.RecordTip(block, preimages, session.recordingChainContext.GetMinBlockNumberAccessed(), session.recordingStateDatabase.CodeHashes(), statedb.UserWasms())
}

func recordReplayInitialStatePreimages(statedb *state.StateDB, chainConfig *params.ChainConfig) error {
	initialArbosState, err := arbosState.OpenSystemArbosState(statedb, nil, true)
	if err != nil {
		return fmt.Errorf("error opening initial ArbOS state: %w", err)
	}
	chainId, err := initialArbosState.ChainId()
	if err != nil {
		return fmt.Errorf("error getting chain ID from initial ArbOS state: %w", err)
	}
	if chainId.Cmp(chainConfig.ChainID) != 0 {
		return fmt.Errorf("unexpected chain ID %v in ArbOS state, expected %v", chainId, chainConfig.ChainID)
	}
	genesisNum, err := initialArbosState.GenesisBlockNum()
	if err != nil {
		return fmt.Errorf("error getting genesis block number from initial ArbOS state: %w", err)
	}
	if expectedNum := chainConfig.ArbitrumChainParams.GenesisBlockNum; genesisNum != expectedNum {
		return fmt.Errorf("unexpected genesis block number %v in ArbOS state, expected %v", genesisNum, expectedNum)
	}
	if _, err := initialArbosState.ChainConfig(); err != nil {
		return fmt.Errorf("error getting chain config from initial ArbOS state: %w", err)
	}
	return nil
}

// must hold createBlockMutex
func (s *ExecutionEngine) appendBlock(block *types.Block, statedb *state.StateDB, receipts types.Receipts, duration time.Duration) error {
	var logs []*types.Log
	for _, receipt := range receipts {
		logs = append(logs, receipt.Logs...)
	}
	startTime := time.Now()
	if s.bc.GetVMConfig().Tracer != nil {
		// InsertChain is basically WriteBlockAndSetHeadWithTime along with recomputing
		// the entire block which is also traced which works directly for live-tracing
		if _, err := s.bc.InsertChain([]*types.Block{block}); err != nil {
			return err
		}
	} else {
		status, err := s.bc.WriteBlockAndSetHeadWithTime(block, receipts, logs, statedb, true, duration)
		if err != nil {
			return err
		}
		if status == core.SideStatTy { // TODO: This check can be removed as this WriteStatus is never returned when setting head
			return errors.New("geth rejected block as non-canonical")
		}
	}
	blockWriteToDbTimer.Update(time.Since(startTime).Nanoseconds())
	baseFeeGauge.Update(block.BaseFee().Int64())
	txCountHistogram.Update(int64(len(block.Transactions()) - 1))
	var blockGasused uint64
	for i := 1; i < len(receipts); i++ {
		receipt := receipts[i]
		val := arbmath.SaturatingUSub(receipt.GasUsed, receipt.GasUsedForL1)
		txGasUsedHistogram.Update(int64(val))
		blockGasused += val

		if s.exposeMultiGas {
			for kind := range multiGasUsedSinceStartupCounters {
				amount := receipt.MultiGasUsed.Get(multigas.ResourceKind(kind))
				if amount > 0 {
					multiGasUsedSinceStartupCounters[kind].Inc(int64(amount))
				}
			}
			totalMultiGasUsedSinceStartupCounter.Inc(int64(receipt.MultiGasUsed.SingleGas()))
		}
	}
	blockGasUsedHistogram.Update(int64(blockGasused))
	gasUsedSinceStartupCounter.Inc(int64(blockGasused))
	s.updateL1GasPriceEstimateMetric()
	return nil
}

func (s *ExecutionEngine) resultFromHeader(header *types.Header) (*execution.MessageResult, error) {
	if header == nil {
		return nil, ResultNotFound
	}
	info := types.DeserializeHeaderExtraInformation(header)
	return &execution.MessageResult{
		BlockHash: header.Hash(),
		SendRoot:  info.SendRoot,
	}, nil
}

func (s *ExecutionEngine) ResultAtMessageIndex(msgIdx arbutil.MessageIndex) (*execution.MessageResult, error) {
	return s.resultFromHeader(s.bc.GetHeaderByNumber(s.MessageIndexToBlockNumber(msgIdx)))
}

func (s *ExecutionEngine) updateL1GasPriceEstimateMetric() {
	bc := s.bc
	latestHeader := bc.CurrentBlock()
	latestState, err := bc.StateAt(latestHeader)
	if err != nil {
		log.Error("error getting latest statedb while fetching l2 Estimate of L1 GasPrice")
		return
	}
	arbState, err := arbosState.OpenSystemArbosState(latestState, nil, true)
	if err != nil {
		log.Error("error opening system arbos state while fetching l2 Estimate of L1 GasPrice")
		return
	}
	l2EstimateL1GasPrice, err := arbState.L1PricingState().PricePerUnit()
	if err != nil {
		log.Error("error fetching l2 Estimate of L1 GasPrice")
		return
	}
	l1GasPriceEstimateGauge.Update(l2EstimateL1GasPrice.Int64())
}

// getL1PricingSurplusAndUnitsSinceUpdate reads surplus and unitsSinceUpdate from a
// single snapshot: they move together on-chain, so reading both at once keeps
// expectedSurplus consistent (two snapshots could straddle a block and drift).
func (s *ExecutionEngine) getL1PricingSurplusAndUnitsSinceUpdate() (surplus int64, unitsSinceUpdate uint64, err error) {
	bc := s.bc
	latestHeader := bc.CurrentBlock()
	latestState, err := bc.StateAt(latestHeader)
	if err != nil {
		return 0, 0, fmt.Errorf("error getting latest statedb while fetching current L1 pricing surplus: %w", err)
	}
	arbState, err := arbosState.OpenSystemArbosState(latestState, nil, true)
	if err != nil {
		return 0, 0, fmt.Errorf("error opening system arbos state while fetching current L1 pricing surplus: %w", err)
	}
	l1PricingState := arbState.L1PricingState()
	surplusBig, err := l1PricingState.GetL1PricingSurplus()
	if err != nil {
		return 0, 0, fmt.Errorf("error fetching current L1 pricing surplus: %w", err)
	}
	unitsSinceUpdate, err = l1PricingState.UnitsSinceUpdate()
	if err != nil {
		return 0, 0, fmt.Errorf("error fetching L1 pricing units since update: %w", err)
	}
	return surplusBig.Int64(), unitsSinceUpdate, nil
}

func (s *ExecutionEngine) cacheL1PriceDataOfMsg(msgIdx arbutil.MessageIndex, block *types.Block, blockBuiltUsingDelayedMessage bool) {
	var callDataUnits uint64
	if !blockBuiltUsingDelayedMessage {
		// s.cachedL1PriceData tracks L1 price data for messages posted by Nitro,
		// so delayed messages should not update cummulative values kept on it.

		for _, tx := range block.Transactions() {
			_, cachedUnits := tx.GetRawCachedCalldataUnits()
			callDataUnits += cachedUnits
		}
	}

	s.cachedL1PriceData.mutex.Lock()
	defer s.cachedL1PriceData.mutex.Unlock()

	resetCache := func() {
		s.cachedL1PriceData.startOfL1PriceDataCache = msgIdx
		s.cachedL1PriceData.endOfL1PriceDataCache = msgIdx
		s.cachedL1PriceData.msgToL1PriceData = []L1PriceDataOfMsg{{
			callDataUnits:            callDataUnits,
			cummulativeCallDataUnits: callDataUnits,
		}}
	}
	size := len(s.cachedL1PriceData.msgToL1PriceData)
	if size == 0 ||
		s.cachedL1PriceData.startOfL1PriceDataCache == 0 ||
		s.cachedL1PriceData.endOfL1PriceDataCache == 0 ||
		arbutil.MessageIndex(size) != s.cachedL1PriceData.endOfL1PriceDataCache-s.cachedL1PriceData.startOfL1PriceDataCache+1 {
		resetCache()
		return
	}
	if msgIdx != s.cachedL1PriceData.endOfL1PriceDataCache+1 {
		if msgIdx > s.cachedL1PriceData.endOfL1PriceDataCache+1 {
			log.Info("message position higher then current end of l1 price data cache, resetting cache to this message")
			resetCache()
		} else if msgIdx < s.cachedL1PriceData.startOfL1PriceDataCache {
			log.Info("message position lower than start of l1 price data cache, ignoring")
		} else {
			log.Info("message position already seen in l1 price data cache, ignoring")
		}
	} else {
		cummulativeCallDataUnits := s.cachedL1PriceData.msgToL1PriceData[size-1].cummulativeCallDataUnits
		s.cachedL1PriceData.msgToL1PriceData = append(s.cachedL1PriceData.msgToL1PriceData, L1PriceDataOfMsg{
			callDataUnits:            callDataUnits,
			cummulativeCallDataUnits: cummulativeCallDataUnits + callDataUnits,
		})
		s.cachedL1PriceData.endOfL1PriceDataCache = msgIdx
	}
}

// Best-effort cache warming; failures must not affect the real digest path, so panics are recovered.
func (s *ExecutionEngine) prefetchNextBlock(msgForPrefetch *arbostypes.MessageWithMetadata) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("panic during prefetch block creation",
				"recover", r, "stack", string(debug.Stack()))
		}
	}()
	if _, _, _, err := s.createBlockFromNextMessage(msgForPrefetch, true, false); err != nil {
		log.Warn("error during prefetch block creation", "err", err)
	}
}

// DigestMessage is used to create a block by executing msg against the latest state and storing it.
// Also, while creating a block by executing msg against the latest state,
// in parallel, creates a block by executing msgForPrefetch (msg+1) against the latest state
// but does not store the block.
// This helps in filling the cache, so that the next block creation is faster.
func (s *ExecutionEngine) DigestMessage(msgIdx arbutil.MessageIndex, msg *arbostypes.MessageWithMetadata, msgForPrefetch *arbostypes.MessageWithMetadata) (*execution.MessageResult, error) {
	if !s.createBlocksMutex.TryLock() {
		return nil, errors.New("createBlock mutex held")
	}
	defer s.createBlocksMutex.Unlock()
	return s.digestMessageWithBlockMutex(msgIdx, msg, msgForPrefetch)
}

func (s *ExecutionEngine) digestMessageWithBlockMutex(msgIdxToDigest arbutil.MessageIndex, msg *arbostypes.MessageWithMetadata, msgForPrefetch *arbostypes.MessageWithMetadata) (*execution.MessageResult, error) {
	currentHeader, err := s.getCurrentHeader()
	if err != nil {
		return nil, err
	}
	curMsgIdx, err := s.BlockNumberToMessageIndex(currentHeader.Number.Uint64())
	if err != nil {
		return nil, err
	}
	if curMsgIdx+1 != msgIdxToDigest {
		return nil, fmt.Errorf("wrong message number in digest got %d expected %d", msgIdxToDigest, curMsgIdx+1)
	}

	startTime := time.Now()
	if s.prefetchBlock && msgForPrefetch != nil {
		go s.prefetchNextBlock(msgForPrefetch)
	}

	block, statedb, receipts, err := s.createBlockFromNextMessage(msg, false, false)
	if err != nil {
		return nil, err
	}
	blockCalcTime := time.Since(startTime)
	blockExecutionTimer.Update(blockCalcTime.Nanoseconds())

	err = s.appendBlock(block, statedb, receipts, blockCalcTime)
	if err != nil {
		return nil, err
	}
	s.cacheL1PriceDataOfMsg(msgIdxToDigest, block, false)

	if time.Now().After(s.nextScheduledVersionCheck) {
		s.nextScheduledVersionCheck = time.Now().Add(time.Minute)
		arbState, err := arbosState.OpenSystemArbosState(statedb, nil, true)
		if err != nil {
			return nil, err
		}
		version, timestampInt, err := arbState.GetScheduledUpgrade()
		if err != nil {
			return nil, err
		}
		var timeUntilUpgrade time.Duration
		var timestamp time.Time
		if timestampInt == 0 {
			// This upgrade will take effect in the next block
			timestamp = time.Now()
		} else {
			// This upgrade is scheduled for the future
			timestamp = time.Unix(int64(timestampInt), 0)
			timeUntilUpgrade = time.Until(timestamp)
		}
		logLevel := log.Warn
		if timeUntilUpgrade < time.Hour*24 {
			logLevel = log.Error
		}
		if version > params.MaxArbosVersionSupported {
			logLevel(
				"you need to update your node to the latest version before this scheduled ArbOS upgrade",
				"timeUntilUpgrade", timeUntilUpgrade,
				"upgradeScheduledFor", timestamp,
				"maxSupportedArbosVersion", params.MaxArbosVersionSupported,
				"pendingArbosUpgradeVersion", version,
			)
		}
	}

	sharedmetrics.UpdateSequenceNumberInBlockGauge(msgIdxToDigest)
	s.latestBlockMutex.Lock()
	s.latestBlock = block
	s.latestBlockMutex.Unlock()
	select {
	case s.newBlockNotifier <- struct{}{}:
	default:
	}

	msgResult, err := s.resultFromHeader(block.Header())
	if err != nil {
		return nil, err
	}
	return msgResult, nil
}

func (s *ExecutionEngine) ArbOSVersionForMessageIndex(msgIdx arbutil.MessageIndex) containers.PromiseInterface[uint64] {
	block := s.bc.GetBlockByNumber(s.MessageIndexToBlockNumber(msgIdx))
	if block == nil {
		return containers.NewReadyPromise(uint64(0), fmt.Errorf("couldn't find block for message index %d", msgIdx))
	}
	extra := types.DeserializeHeaderExtraInformation(block.Header())
	return containers.NewReadyPromise(extra.ArbOSFormatVersion, nil)
}

func (s *ExecutionEngine) Start(ctxIn context.Context) error {
	s.StopWaiter.Start(ctxIn, s)

	ctx, err := s.GetContextSafe()
	if err != nil {
		return err
	}

	if s.transactionFiltererRPCClient != nil {
		err := s.transactionFiltererRPCClient.Start(ctx)
		if err != nil {
			return fmt.Errorf("failed to start transaction filterer RPC client: %w", err)
		}
		s.TrackChild(s.transactionFiltererRPCClient)
	}

	s.LaunchThread(func(ctx context.Context) {
		var lastBlock *types.Block
		for {
			select {
			case <-s.newBlockNotifier:
			case <-ctx.Done():
				return
			}
			s.latestBlockMutex.Lock()
			block := s.latestBlock
			s.latestBlockMutex.Unlock()
			if block != nil && (lastBlock == nil || block.Hash() != lastBlock.Hash()) {
				log.Info(
					"created block",
					"l2Block", block.Number(),
					"l2BlockHash", block.Hash(),
				)
				lastBlock = block
				select {
				case <-time.After(time.Second):
				case <-ctx.Done():
					return
				}
			}
		}
	})
	if !s.disableStylusCacheMetricsCollection {
		// periodically update stylus cache metrics
		s.LaunchThread(func(ctx context.Context) {
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Minute):
					programs.UpdateWasmCacheMetrics()
				}
			}
		})
	}

	return nil
}

func (s *ExecutionEngine) ShouldTriggerMaintenance(trieLimitBeforeFlushMaintenance time.Duration) bool {
	if s.runningMaintenance.Load() {
		return false
	}

	procTimeBeforeFlush, err := s.bc.ProcTimeBeforeFlush()
	if err != nil {
		log.Error("failed to get time before flush", "err")
		return false
	}

	if procTimeBeforeFlush <= trieLimitBeforeFlushMaintenance/2 {
		log.Warn("Time before flush is too low, maintenance should be triggered soon", "procTimeBeforeFlush", procTimeBeforeFlush)
	}
	return procTimeBeforeFlush <= trieLimitBeforeFlushMaintenance
}

func (s *ExecutionEngine) TriggerMaintenance(capLimit uint64) {
	if s.runningMaintenance.Swap(true) {
		log.Info("Maintenance already running, skipping")
		return
	}

	// Flushing the trie DB can be a long operation, so we run it in a new thread
	s.LaunchThread(func(ctx context.Context) {
		defer s.runningMaintenance.Store(false)

		s.createBlocksMutex.Lock()
		defer s.createBlocksMutex.Unlock()

		log.Info("Flushing trie db through maintenance, it can take a while")
		err := s.bc.FlushTrieDB(common.StorageSize(capLimit))
		if err != nil {
			log.Error("Failed to flush trie db through maintenance", "err", err)
		} else {
			log.Info("Flushed trie db through maintenance completed successfully")
		}
	})
}

func (s *ExecutionEngine) MaintenanceStatus() *execution.MaintenanceStatus {
	return &execution.MaintenanceStatus{
		IsRunning: s.runningMaintenance.Load(),
	}
}

func (s *ExecutionEngine) SetEventFilter(ef *eventfilter.EventFilter) {
	s.eventFilter = ef
}

func (s *ExecutionEngine) SetTransactionFiltererRPCClient(client *TransactionFiltererRPCClient) {
	s.transactionFiltererRPCClient = client
}

func (s *ExecutionEngine) SetTransactionBroadcaster(tb transactionBroadcaster) {
	s.transactionBroadcaster = tb
}

func (s *ExecutionEngine) isTxHashInOnchainFilter(txHash common.Hash) (bool, error) {
	currentHeader, err := s.getCurrentHeader()
	if err != nil {
		return false, err
	}

	statedb, err := s.bc.StateAt(currentHeader)
	if err != nil {
		return false, err
	}

	arbState, err := arbosState.OpenSystemArbosState(statedb, nil, true)
	if err != nil {
		return false, err
	}

	return arbState.FilteredTransactions().IsFiltered(txHash)
}

// SubscribeWaitingForFilteredTx signals a halt, a hash refresh, and each time a
// halt is cleared. The testing.T marks the method test-only.
func (s *ExecutionEngine) SubscribeWaitingForFilteredTx(t *testing.T) (<-chan struct{}, func()) {
	return s.waitingForFilteredTxFeed.Subscribe()
}

// WaitingForFilteredTx returns the tx hashes being waited on, or nil and false if not halted.
// Takes a testing.T to prevent production code from calling this test-only function.
func (s *ExecutionEngine) WaitingForFilteredTx(t *testing.T) ([]common.Hash, bool) {
	s.delayedMsgsMutex.Lock()
	defer s.delayedMsgsMutex.Unlock()
	if s.waitingForFilteredTx == nil {
		return nil, false
	}
	return s.waitingForFilteredTx.TxHashes, true
}
