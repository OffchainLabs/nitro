// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbnode

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/offchainlabs/nitro/arbnode/db/schema"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/broadcastclient"
	"github.com/offchainlabs/nitro/broadcaster"
	"github.com/offchainlabs/nitro/broadcaster/message"
	"github.com/offchainlabs/nitro/execution"
	"github.com/offchainlabs/nitro/staker"
	"github.com/offchainlabs/nitro/util"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/changefeed"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/sharedmetrics"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

var (
	messageTimer = metrics.NewRegisteredHistogram("arb/txstreamer/message/duration", nil, metrics.NewBoundedHistogramSample())
)

type BatchDataProvider interface {
	GetBatchCount() (uint64, error)
	GetBatchMessageCount(seqNum uint64) (arbutil.MessageIndex, error)
	GetDelayedAcc(seqNum uint64) (common.Hash, error)
	GetSequencerMessageBytes(ctx context.Context, seqNum uint64) ([]byte, common.Hash, error)
	GetSequencerMessageBytesForParentBlock(ctx context.Context, seqNum uint64, parentChainBlock uint64) ([]byte, common.Hash, error)
	FindParentChainBlockContainingDelayed(ctx context.Context, index uint64) (uint64, error)
}

// TransactionStreamer produces blocks from a node's L1 messages, storing the results in the blockchain and recording their positions
// The streamer is notified when there's new batches to process
type TransactionStreamer struct {
	stopwaiter.StopWaiter

	chainConfig    *params.ChainConfig
	execClient     execution.ExecutionClient
	execSequencer  containers.Option[execution.ExecutionSequencer]
	prevHeadMsgIdx *arbutil.MessageIndex
	validator      *staker.BlockValidator

	db           ethdb.Database
	fatalErrChan chan<- error
	config       TransactionStreamerConfigFetcher

	insertionMutex sync.Mutex // cannot be acquired while reorgMutex is held
	// blockProductionMutex gates every action that produces a block on the
	// execution side (digest, sequence, reorg, resequence), so those actions are
	// mutually exclusive at the consensus layer rather than relying on the
	// execution engine's createBlocksMutex to reject concurrent callers.
	blockProductionMutex sync.Mutex
	reorgMutex           sync.RWMutex
	newMessageNotifier   chan struct{}
	messageCountFeed     changefeed.Feed

	nextAllowedFeedReorgLog time.Time

	broadcasterQueuedMessages            []arbostypes.MessageWithMetadataAndBlockInfo
	broadcasterQueuedMessagesFirstMsgIdx atomic.Uint64
	broadcasterQueuedMessagesActiveReorg bool
	receivedFeedMessage                  atomic.Bool

	coordinator       *SeqCoordinator
	broadcastServer   *broadcaster.Broadcaster
	batchDataProvider BatchDataProvider
	delayedBridge     *DelayedBridge

	trackBlockMetadataFrom arbutil.MessageIndex
	syncTillMessage        arbutil.MessageIndex

	// Throttles log spam on transient AccumulatorNotFoundErr in ExecuteNextMsg
	// (e.g. during sync, broadcast-feed lead, or inbox reorg windows). Single-goroutine
	// access via the executeMessages loop, so no lock is needed.
	accNotFoundErrHandler *util.EphemeralErrorHandler
	// Keeps a node whose init message never arrives from holding silently.
	emptyConsensusHandler *util.EphemeralErrorHandler
}

type TransactionStreamerConfig struct {
	MaxBroadcasterQueueSize     int                                `koanf:"max-broadcaster-queue-size"`
	MaxReorgResequenceDepth     int64                              `koanf:"max-reorg-resequence-depth" reload:"hot"`
	ExecuteMessageLoopDelay     time.Duration                      `koanf:"execute-message-loop-delay" reload:"hot"`
	SyncTillBlock               uint64                             `koanf:"sync-till-block"`
	TrackBlockMetadataFrom      uint64                             `koanf:"track-block-metadata-from"`
	ShutdownOnBlockhashMismatch bool                               `koanf:"shutdown-on-blockhash-mismatch"`
	Dangerous                   TransactionStreamerDangerousConfig `koanf:"dangerous"`
}

type TransactionStreamerConfigFetcher func() *TransactionStreamerConfig

var DefaultTransactionStreamerConfig = TransactionStreamerConfig{
	MaxBroadcasterQueueSize:     50_000,
	MaxReorgResequenceDepth:     1024,
	ExecuteMessageLoopDelay:     time.Millisecond * 100,
	SyncTillBlock:               0,
	TrackBlockMetadataFrom:      0,
	ShutdownOnBlockhashMismatch: true,
	Dangerous:                   DefaultTransactionStreamerDangerousConfig,
}

var TestTransactionStreamerConfig = TransactionStreamerConfig{
	MaxBroadcasterQueueSize:     10_000,
	MaxReorgResequenceDepth:     128 * 1024,
	ExecuteMessageLoopDelay:     time.Millisecond,
	SyncTillBlock:               0,
	TrackBlockMetadataFrom:      0,
	ShutdownOnBlockhashMismatch: false,
	Dangerous:                   DefaultTransactionStreamerDangerousConfig,
}

func TransactionStreamerConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Int(prefix+".max-broadcaster-queue-size", DefaultTransactionStreamerConfig.MaxBroadcasterQueueSize, "maximum cache of pending broadcaster messages")
	f.Int64(prefix+".max-reorg-resequence-depth", DefaultTransactionStreamerConfig.MaxReorgResequenceDepth, "maximum number of messages to attempt to resequence on reorg (0 = never resequence, -1 = always resequence)")
	f.Duration(prefix+".execute-message-loop-delay", DefaultTransactionStreamerConfig.ExecuteMessageLoopDelay, "delay when polling calls to execute messages")
	f.Uint64(prefix+".sync-till-block", DefaultTransactionStreamerConfig.SyncTillBlock, "node will not sync past this block")
	f.Uint64(prefix+".track-block-metadata-from", DefaultTransactionStreamerConfig.TrackBlockMetadataFrom, "block number to start saving blockmetadata, 0 to disable")
	f.Bool(prefix+".shutdown-on-blockhash-mismatch", DefaultTransactionStreamerConfig.ShutdownOnBlockhashMismatch, "when true (default), on a feed-vs-local block hash mismatch the node refuses to process further messages and shuts down gracefully; set to false only if you trust local execution over the feed and want to keep processing")
	TransactionStreamerDangerousConfigAddOptions(prefix+".dangerous", f)
}

type TransactionStreamerDangerousConfig struct {
	CheckStoredResultBlockhash bool `koanf:"check-stored-result-blockhash"`
}

var DefaultTransactionStreamerDangerousConfig = TransactionStreamerDangerousConfig{
	CheckStoredResultBlockhash: false,
}

func TransactionStreamerDangerousConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".check-stored-result-blockhash", DefaultTransactionStreamerDangerousConfig.CheckStoredResultBlockhash, "check block hash against the previously stored message result and stop processing messages in case of mismatch; if the stored result is not available only a warning is logged; dangerous, intended only for debugging")
}

func NewTransactionStreamer(
	ctx context.Context,
	db ethdb.Database,
	chainConfig *params.ChainConfig,
	execClient execution.ExecutionClient,
	execSequencer containers.Option[execution.ExecutionSequencer],
	broadcastServer *broadcaster.Broadcaster,
	fatalErrChan chan<- error,
	config TransactionStreamerConfigFetcher,
) (*TransactionStreamer, error) {
	streamer := &TransactionStreamer{
		execClient:         execClient,
		execSequencer:      execSequencer,
		chainConfig:        chainConfig,
		db:                 db,
		newMessageNotifier: make(chan struct{}, 1),
		broadcastServer:    broadcastServer,
		fatalErrChan:       fatalErrChan,
		config:             config,
		accNotFoundErrHandler: util.NewEphemeralErrorHandlerWithSentinel(
			5*time.Minute, AccumulatorNotFoundErr, time.Minute,
		),
		emptyConsensusHandler: util.NewEphemeralErrorHandlerWithSentinel(
			emptyConsensusErrorAfter, errConsensusEmpty, emptyConsensusWarnAfter,
		),
	}
	err := streamer.cleanupInconsistentState()
	if err != nil {
		return nil, err
	}
	return streamer, nil
}

// Represents a block's hash in the database.
// Necessary because RLP decoder doesn't produce nil values by default.
type blockHashDBValue struct {
	BlockHash *common.Hash `rlp:"nil"`
}

const (
	BlockHashFromFeedMismatchLogMsg         = "BlockHash from feed doesn't match locally computed hash. Check feed source."
	BlockHashFromStoredResultMismatchLogMsg = "BlockHash from stored result doesn't match locally computed hash. Refusing to process further messages."
	FailedToGetMsgResultFromDB              = "Reading message result remotely."
)

var (
	ErrNoMessages     = errors.New("No messages stored in the database.")
	errConsensusEmpty = errors.New("consensus DB has not received the init message")
)

const (
	emptyConsensusWarnAfter  = 30 * time.Second
	emptyConsensusErrorAfter = 5 * time.Minute
)

// Encodes a uint64 as bytes in a lexically sortable manner for database iteration.
// Generally this is only used for database keys, which need sorted.
// A shorter RLP encoding is usually used for database values.
func uint64ToKey(x uint64) []byte {
	data := make([]byte, 8)
	binary.BigEndian.PutUint64(data, x)
	return data
}

func (s *TransactionStreamer) SetBlockValidator(validator *staker.BlockValidator) {
	if s.Started() {
		panic("trying to set coordinator after start")
	}
	if s.validator != nil {
		panic("trying to set coordinator when already set")
	}
	s.validator = validator
}

func (s *TransactionStreamer) SetSeqCoordinator(coordinator *SeqCoordinator) error {
	if s.Started() {
		return errors.New("trying to set coordinator after start")
	}
	if s.coordinator != nil {
		return errors.New("trying to set coordinator when already set")
	}
	s.coordinator = coordinator
	return nil
}

func (s *TransactionStreamer) SetBatchDataProvider(provider BatchDataProvider, delayedBridge *DelayedBridge) error {
	if s.Started() {
		return errors.New("trying to set batch data provider after start")
	}
	if s.batchDataProvider != nil || s.delayedBridge != nil {
		return errors.New("trying to set batch data provider when already set")
	}
	s.batchDataProvider = provider
	s.delayedBridge = delayedBridge
	return nil
}

func (s *TransactionStreamer) ChainConfig() *params.ChainConfig {
	return s.chainConfig
}

func (s *TransactionStreamer) cleanupInconsistentState() error {
	// If it doesn't exist yet, set the message count to 0
	hasMessageCount, err := s.db.Has(schema.MessageCountKey)
	if err != nil {
		return err
	}
	if !hasMessageCount {
		err := setMessageCount(s.db, 0)
		if err != nil {
			return err
		}
	}
	// Remove any trailing entries (with index >= messageCount) to keep DB consistent on startup
	count, err := s.GetMessageCount()
	if err != nil {
		return err
	}
	batch := s.db.NewBatch()
	startKey := uint64ToKey(uint64(count))
	if err := deleteStartingAt(s.db, batch, messagePrefix, startKey); err != nil {
		return err
	}
	if err := deleteStartingAt(s.db, batch, blockHashInputFeedPrefix, startKey); err != nil {
		return err
	}
	if err := deleteStartingAt(s.db, batch, blockMetadataInputFeedPrefix, startKey); err != nil {
		return err
	}
	if err := deleteStartingAt(s.db, batch, missingBlockMetadataInputFeedPrefix, startKey); err != nil {
		return err
	}
	if err := deleteStartingAt(s.db, batch, messageResultPrefix, startKey); err != nil {
		return err
	}
	if err := batch.Write(); err != nil {
		return err
	}
	return nil
}

func (s *TransactionStreamer) ReorgAt(firstMsgIdxReorged arbutil.MessageIndex) error {
	return s.ReorgAtAndEndBatch(s.db.NewBatch(), firstMsgIdxReorged)
}

// resequenceReorgedMessages reinserts the messages that were excluded from the
// chain after a reorg. The sequencer does this as a best-effort task: these
// messages don't need to be included because they are no longer canonical. Note
// that some of their transactions can fail because the state of the chain has
// changed since they were originally included.
func (s *TransactionStreamer) resequenceReorgedMessages(msgs []*arbostypes.MessageWithMetadata) {
	if len(msgs) == 0 {
		return
	}
	if s.execSequencer.IsNone() {
		return
	}
	execSequencer := s.execSequencer.Unwrap()

	if !execSequencer.IsActive() {
		log.Warn("Sequencer is not active, not resequencing reorged messages")
		return
	}

	s.blockProductionMutex.Lock()
	defer s.blockProductionMutex.Unlock()

	for _, msg := range msgs {
		sequencedMsg, err := execSequencer.ResequenceReorgedMessage(msg)
		if err != nil {
			if errors.Is(err, execution.ExecutionEngineBlockCreationStopped) {
				log.Info("stopping resequencing reorged messages: execution engine block creation stopped")
				return
			}
			// Best-effort: skip this message and keep resequencing the rest.
			log.Error("failed to resequence reorged message, skipping it", "err", err)
			continue
		}

		if sequencedMsg == nil {
			continue
		}

		if err := s.WriteSequencedMsg(sequencedMsg); err != nil {
			log.Error("failed to write resequenced reorged message, skipping it", "msg", sequencedMsg, "err", err)
			continue
		}

		if err := execSequencer.AppendLastSequencedBlock(); err != nil {
			log.Error("failed to append resequenced reorged block, skipping it", "msg", sequencedMsg, "err", err)
			continue
		}
	}
}

func (s *TransactionStreamer) ReorgAtAndEndBatch(batch ethdb.Batch, firstMsgIdxReorged arbutil.MessageIndex) error {
	s.insertionMutex.Lock()
	defer s.insertionMutex.Unlock()

	oldMessages, err := s.addMessagesAndReorg(batch, firstMsgIdxReorged, nil)
	if err != nil {
		return err
	}
	if err := s.commitMessageCount(batch); err != nil {
		return err
	}
	s.resequenceReorgedMessages(oldMessages)
	return nil
}

// commitMessageCount writes batch and signals the message count subscribers.
// Every batch that changes the count must commit through commitMessageCount.
func (s *TransactionStreamer) commitMessageCount(batch ethdb.Batch) error {
	if err := batch.Write(); err != nil {
		return err
	}
	s.messageCountFeed.Notify()
	return nil
}

func deleteStartingAt(db ethdb.Database, batch ethdb.Batch, prefix []byte, minKey []byte) error {
	iter := db.NewIterator(prefix, minKey)
	defer iter.Release()
	for iter.Next() {
		err := batch.Delete(iter.Key())
		if err != nil {
			return err
		}
	}
	return iter.Error()
}

// deleteFromRange deletes key ranging from startMinKey(inclusive) to endMinKey(exclusive)
// might have deleted some keys even if returning an error
func deleteFromRange(ctx context.Context, db ethdb.Database, prefix []byte, startMinKey uint64, endMinKey uint64) ([]uint64, error) {
	batch := db.NewBatch()
	startIter := db.NewIterator(prefix, uint64ToKey(startMinKey))
	defer startIter.Release()
	prunedKeysRange := make([]uint64, 0, 2) // at most 2 elements: range start and end
	for startIter.Next() {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		currentKey := binary.BigEndian.Uint64(bytes.TrimPrefix(startIter.Key(), prefix))
		if currentKey >= endMinKey {
			break
		}
		if len(prunedKeysRange) == 0 || len(prunedKeysRange) == 1 {
			prunedKeysRange = append(prunedKeysRange, currentKey)
		} else {
			prunedKeysRange[1] = currentKey
		}
		err := batch.Delete(startIter.Key())
		if err != nil {
			return nil, err
		}
		if batch.ValueSize() >= ethdb.IdealBatchSize {
			if err := batch.Write(); err != nil {
				return nil, err
			}
			batch.Reset()
		}
	}
	if err := startIter.Error(); err != nil {
		return nil, err
	}
	if batch.ValueSize() > 0 {
		if err := batch.Write(); err != nil {
			return nil, err
		}
	}
	return prunedKeysRange, nil
}

// The insertion mutex must be held. This acquires the reorg mutex.
func (s *TransactionStreamer) addMessagesAndReorg(batch ethdb.Batch, msgIdxOfFirstMsgToAdd arbutil.MessageIndex, newMessages []arbostypes.MessageWithMetadataAndBlockInfo) ([]*arbostypes.MessageWithMetadata, error) {
	if msgIdxOfFirstMsgToAdd == 0 {
		return nil, errors.New("cannot reorg out init message")
	}
	lastDelayedMsgIdx, err := s.getPrevPrevDelayedRead(msgIdxOfFirstMsgToAdd)
	if err != nil {
		return nil, err
	}
	var oldMessages []*arbostypes.MessageWithMetadata

	currentHeadMsgIdx, err := s.GetHeadMessageIndex()
	if err != nil {
		return nil, err
	}

	config := s.config()

	numberOfOldMsgsAfterLastMsgToKeep := currentHeadMsgIdx - msgIdxOfFirstMsgToAdd + 1
	// #nosec G115
	numberOfOldMsgsToResequence := min(
		arbutil.MessageIndex(config.MaxReorgResequenceDepth),
		numberOfOldMsgsAfterLastMsgToKeep,
	)
	if config.MaxReorgResequenceDepth >= 0 && numberOfOldMsgsToResequence < numberOfOldMsgsAfterLastMsgToKeep {
		log.Error(
			"unable to re-sequence all old messages because there are too many",
			"msgIdxOfFirstMsgToAdd", msgIdxOfFirstMsgToAdd,
			"removingMessages", numberOfOldMsgsAfterLastMsgToKeep-numberOfOldMsgsToResequence,
			"maxReorgResequenceDepth", config.MaxReorgResequenceDepth,
		)
	}
	// Gets old messages to re-sequence.
	for msgIdx := msgIdxOfFirstMsgToAdd; msgIdx < msgIdxOfFirstMsgToAdd+numberOfOldMsgsToResequence; msgIdx++ {
		oldMessage, err := s.GetMessage(msgIdx)
		if err != nil {
			log.Error("unable to lookup old message for re-sequencing", "msgIdx", msgIdx, "err", err)
			break
		}

		if oldMessage.Message == nil || oldMessage.Message.Header == nil {
			continue
		}

		header := oldMessage.Message.Header

		if header.RequestId != nil {
			delayedMsgIdx := header.RequestId.Big().Uint64()
			if delayedMsgIdx+1 != oldMessage.DelayedMessagesRead {
				log.Error("delayed message header RequestId doesn't match database DelayedMessagesRead", "header", oldMessage.Message.Header, "delayedMessagesRead", oldMessage.DelayedMessagesRead)
				continue
			}

			if delayedMsgIdx != lastDelayedMsgIdx {
				// This is the wrong position for the delayed message
				continue
			}

			if s.batchDataProvider != nil && s.delayedBridge != nil {
				// this is a delayed message. Should be resequenced if all 3 agree:
				// oldMessage, accumulator stored in tracker, and the message re-read from l1
				expectedAcc, err := s.batchDataProvider.GetDelayedAcc(delayedMsgIdx)
				if err != nil {
					if !strings.Contains(err.Error(), "not found") {
						log.Error("reorg-resequence: failed to read expected accumulator", "err", err)
					}
					continue
				}
				msgBlockNum := new(big.Int).SetUint64(oldMessage.Message.Header.BlockNumber)
				delayedInBlock, err := s.delayedBridge.LookupMessagesInRange(s.GetContext(), msgBlockNum, msgBlockNum, nil)
				if err != nil {
					log.Error("reorg-resequence: failed to serialize old delayed message from database", "err", err)
					continue
				}
				messageFound := false
			delayedInBlockLoop:
				for _, delayedFound := range delayedInBlock {
					if delayedFound.Message.Header.RequestId.Big().Uint64() != delayedMsgIdx {
						continue delayedInBlockLoop
					}
					if expectedAcc == delayedFound.AfterInboxAcc() && delayedFound.Message.Equals(oldMessage.Message) {
						messageFound = true
					}
					break delayedInBlockLoop
				}
				if !messageFound {
					continue
				}
			}
			lastDelayedMsgIdx++
		}

		oldMessages = append(oldMessages, oldMessage)
	}

	s.blockProductionMutex.Lock()
	defer s.blockProductionMutex.Unlock()

	s.reorgMutex.Lock()
	defer s.reorgMutex.Unlock()

	messagesResults, err := s.execClient.Reorg(msgIdxOfFirstMsgToAdd, newMessages).Await(s.GetContext())
	if err != nil {
		return nil, err
	}

	messagesWithComputedBlockHash := make([]arbostypes.MessageWithMetadataAndBlockInfo, 0, len(messagesResults))
	for i := 0; i < len(messagesResults); i++ {
		messagesWithComputedBlockHash = append(messagesWithComputedBlockHash, arbostypes.MessageWithMetadataAndBlockInfo{
			MessageWithMeta: newMessages[i].MessageWithMeta,
			BlockHash:       &messagesResults[i].BlockHash,
			BlockMetadata:   nil,
		})
	}
	s.broadcastMessages(messagesWithComputedBlockHash, msgIdxOfFirstMsgToAdd)

	if s.validator != nil {
		err = s.validator.Reorg(s.GetContext(), msgIdxOfFirstMsgToAdd)
		if err != nil {
			return nil, err
		}
	}

	err = deleteStartingAt(s.db, batch, schema.MessageResultPrefix, uint64ToKey(uint64(msgIdxOfFirstMsgToAdd)))
	if err != nil {
		return nil, err
	}
	err = deleteStartingAt(s.db, batch, schema.BlockHashInputFeedPrefix, uint64ToKey(uint64(msgIdxOfFirstMsgToAdd)))
	if err != nil {
		return nil, err
	}
	err = deleteStartingAt(s.db, batch, schema.BlockMetadataInputFeedPrefix, uint64ToKey(uint64(msgIdxOfFirstMsgToAdd)))
	if err != nil {
		return nil, err
	}
	err = deleteStartingAt(s.db, batch, schema.MissingBlockMetadataInputFeedPrefix, uint64ToKey(uint64(msgIdxOfFirstMsgToAdd)))
	if err != nil {
		return nil, err
	}
	err = deleteStartingAt(s.db, batch, schema.MessagePrefix, uint64ToKey(uint64(msgIdxOfFirstMsgToAdd)))
	if err != nil {
		return nil, err
	}

	for i := 0; i < len(messagesResults); i++ {
		// #nosec G115
		msgIdx := msgIdxOfFirstMsgToAdd + arbutil.MessageIndex(i)
		err = s.storeResult(msgIdx, *messagesResults[i], batch)
		if err != nil {
			return nil, err
		}
	}

	return oldMessages, setMessageCount(batch, msgIdxOfFirstMsgToAdd)
}

func setMessageCount(batch ethdb.KeyValueWriter, count arbutil.MessageIndex) error {
	countBytes, err := rlp.EncodeToBytes(count)
	if err != nil {
		return err
	}
	err = batch.Put(schema.MessageCountKey, countBytes)
	if err != nil {
		return err
	}
	sharedmetrics.UpdateSequenceNumberGauge(count)

	return nil
}

func dbKey(prefix []byte, pos uint64) []byte {
	var key []byte
	key = append(key, prefix...)
	key = append(key, uint64ToKey(pos)...)
	return key
}

// Note: if changed to acquire the mutex, some internal users may need to be updated to a non-locking version.
func (s *TransactionStreamer) GetMessage(msgIdx arbutil.MessageIndex) (*arbostypes.MessageWithMetadata, error) {
	key := dbKey(schema.MessagePrefix, uint64(msgIdx))
	data, err := s.db.Get(key)
	if err != nil {
		return nil, err
	}
	var message arbostypes.MessageWithMetadata
	err = rlp.DecodeBytes(data, &message)
	if err != nil {
		return nil, err
	}

	ctx, err := s.GetContextSafe()
	if err != nil {
		return nil, err
	}

	if message.Message.IsBatchGasFieldsMissing() {
		var parentChainBlockNumber *uint64
		if message.DelayedMessagesRead != 0 && s.batchDataProvider != nil {
			localParentChainBlockNumber, err := s.batchDataProvider.FindParentChainBlockContainingDelayed(ctx, message.DelayedMessagesRead-1)
			if err != nil {
				log.Warn("Failed to fetch parent chain block number for delayed message. Will fall back to BatchMetadata", "idx", message.DelayedMessagesRead-1, "err", err)
			} else {
				parentChainBlockNumber = &localParentChainBlockNumber
			}
		}

		if s.batchDataProvider != nil {
			err = message.Message.FillInBatchGasFields(func(batchNum uint64) ([]byte, error) {
				ctx, err := s.GetContextSafe()
				if err != nil {
					return nil, err
				}

				var data []byte
				if parentChainBlockNumber != nil {
					data, _, err = s.batchDataProvider.GetSequencerMessageBytesForParentBlock(ctx, batchNum, *parentChainBlockNumber)
				} else {
					data, _, err = s.batchDataProvider.GetSequencerMessageBytes(ctx, batchNum)
				}
				if err != nil {
					return nil, err
				}

				return data, err
			})
			if err != nil {
				return nil, err
			}
		}
	}
	return &message, nil
}

func (s *TransactionStreamer) getMessageWithMetadataAndBlockInfo(msgIdx arbutil.MessageIndex) (*arbostypes.MessageWithMetadataAndBlockInfo, error) {
	msg, err := s.GetMessage(msgIdx)
	if err != nil {
		return nil, err
	}

	// Get block hash.
	// To keep it backwards compatible, since it is possible that a message related
	// to a sequence number exists in the database, but the block hash doesn't.
	key := dbKey(schema.BlockHashInputFeedPrefix, uint64(msgIdx))
	var blockHash *common.Hash
	data, err := s.db.Get(key)
	if err == nil {
		var blockHashDBVal blockHashDBValue
		err = rlp.DecodeBytes(data, &blockHashDBVal)
		if err != nil {
			return nil, err
		}
		blockHash = blockHashDBVal.BlockHash
	} else if !rawdb.IsDbErrNotFound(err) {
		return nil, err
	}

	blockMetadata, err := s.BlockMetadataAtMessageIndex(msgIdx)
	if err != nil {
		return nil, err
	}

	msgWithBlockInfo := arbostypes.MessageWithMetadataAndBlockInfo{
		MessageWithMeta: *msg,
		BlockHash:       blockHash,
		BlockMetadata:   blockMetadata,
	}
	return &msgWithBlockInfo, nil
}

// SubscribeMessageCount signals every change to the persisted message count,
// reorgs included, and returns a function that stops delivery.
func (s *TransactionStreamer) SubscribeMessageCount() (<-chan struct{}, func()) {
	return s.messageCountFeed.Subscribe()
}

// Note: if changed to acquire the mutex, some internal users may need to be updated to a non-locking version.
func (s *TransactionStreamer) GetMessageCount() (arbutil.MessageIndex, error) {
	countBytes, err := s.db.Get(schema.MessageCountKey)
	if err != nil {
		return 0, err
	}
	var count uint64
	err = rlp.DecodeBytes(countBytes, &count)
	if err != nil {
		return 0, err
	}
	return arbutil.MessageIndex(count), nil
}

func (s *TransactionStreamer) GetHeadMessageIndex() (arbutil.MessageIndex, error) {
	msgCount, err := s.GetMessageCount()
	if err != nil {
		return 0, err
	}
	if msgCount == 0 {
		return 0, ErrNoMessages
	}
	return msgCount - 1, nil
}

func (s *TransactionStreamer) GetProcessedMessageCount(ctx context.Context) (arbutil.MessageIndex, error) {
	msgCount, err := s.GetMessageCount()
	if err != nil {
		return 0, err
	}
	digestedHead, err := s.execClient.HeadMessageIndex().Await(ctx)
	if err != nil {
		return 0, err
	}
	if msgCount > digestedHead+1 {
		return digestedHead + 1, nil
	}
	return msgCount, nil
}

func (s *TransactionStreamer) AddMessages(ctx context.Context, firstMsgIdx arbutil.MessageIndex, messagesAreConfirmed bool, messages []arbostypes.MessageWithMetadata, blockMetadataArr []common.BlockMetadata) error {
	return s.AddMessagesAndEndBatch(ctx, firstMsgIdx, messagesAreConfirmed, messages, blockMetadataArr, nil)
}

// ReceivedFeedMessage reports whether a valid live feed message has arrived since startup.
func (s *TransactionStreamer) ReceivedFeedMessage() bool {
	return s.receivedFeedMessage.Load()
}

func (s *TransactionStreamer) FeedPendingMessageCount() arbutil.MessageIndex {
	firstMsgIdx := s.broadcasterQueuedMessagesFirstMsgIdx.Load()
	if firstMsgIdx == 0 {
		return 0
	}

	s.insertionMutex.Lock()
	defer s.insertionMutex.Unlock()
	firstMsgIdx = s.broadcasterQueuedMessagesFirstMsgIdx.Load()
	if firstMsgIdx == 0 {
		return 0
	}
	return arbutil.MessageIndex(firstMsgIdx + uint64(len(s.broadcasterQueuedMessages)))
}

func parseBroadcastFeedMessages(feedMessages []*message.BroadcastFeedMessage) (arbutil.MessageIndex, []arbostypes.MessageWithMetadataAndBlockInfo, error) {
	broadcastFirstMsgIdx := feedMessages[0].SequenceNumber
	messages := make([]arbostypes.MessageWithMetadataAndBlockInfo, 0, len(feedMessages))
	expectedMsgIdx := broadcastFirstMsgIdx
	for _, feedMessage := range feedMessages {
		if expectedMsgIdx != feedMessage.SequenceNumber {
			return 0, nil, fmt.Errorf("invalid sequence number %v, expected %v", feedMessage.SequenceNumber, expectedMsgIdx)
		}
		if feedMessage.Message.Message == nil || feedMessage.Message.Message.Header == nil {
			return 0, nil, fmt.Errorf("invalid feed message at sequence number %v", feedMessage.SequenceNumber)
		}
		// don't read LegacyBatchGasCost from feed
		feedMessage.Message.Message.ResetLegacyCostFromBatchStats()
		msgWithBlockInfo := arbostypes.MessageWithMetadataAndBlockInfo{
			MessageWithMeta: feedMessage.Message,
			BlockHash:       feedMessage.BlockHash,
			BlockMetadata:   feedMessage.BlockMetadata,
		}
		messages = append(messages, msgWithBlockInfo)
		expectedMsgIdx++
	}
	return broadcastFirstMsgIdx, messages, nil
}

func (s *TransactionStreamer) AddBroadcastBackfillMessages(feedMessages []*message.BroadcastFeedMessage) (int, error) {
	if len(feedMessages) == 0 {
		return 0, nil
	}
	firstMsgIdx, messages, err := parseBroadcastFeedMessages(feedMessages)
	if err != nil {
		return 0, err
	}

	s.insertionMutex.Lock()
	defer s.insertionMutex.Unlock()

	if s.broadcasterQueuedMessagesActiveReorg {
		return 0, broadcastclient.ErrBackfillFeedReorgPending
	}

	msgCount, err := s.GetMessageCount()
	if err != nil {
		return 0, err
	}
	if firstMsgIdx > msgCount {
		// Not contiguous with the database; the backfiller realigns from the message count.
		return 0, nil
	}

	// Skip what the database already holds, and refuse a chunk that disagrees with it.
	numberOfDuplicates, diverged, _, err := s.countDuplicateMessages(firstMsgIdx, messages, nil)
	if err != nil {
		return 0, err
	}
	if diverged {
		return 0, fmt.Errorf("%w at message %v", broadcastclient.ErrBackfillDiverged, firstMsgIdx+arbutil.MessageIndex(numberOfDuplicates))
	}
	messages = messages[numberOfDuplicates:]
	firstMsgIdx += arbutil.MessageIndex(numberOfDuplicates)
	if len(messages) == 0 {
		return 0, nil
	}

	// Where the chunk overlaps the queued live feed, the live feed wins: the write stops at the
	// queue, and addMessagesAndEndBatchImpl splices the queue in from there.
	if len(s.broadcasterQueuedMessages) > 0 {
		queueStart := arbutil.MessageIndex(s.broadcasterQueuedMessagesFirstMsgIdx.Load())
		if queueStart > firstMsgIdx && queueStart < firstMsgIdx+arbutil.MessageIndex(len(messages)) {
			messages = messages[:queueStart-firstMsgIdx]
		}
	}

	oldMessages, err := s.addMessagesAndEndBatchImpl(firstMsgIdx, false, messages, nil)
	if err != nil {
		return 0, fmt.Errorf("error adding backfilled broadcaster messages: %w", err)
	}

	s.resequenceReorgedMessages(oldMessages)

	// Count only the given messages; the write may also have released queued live messages.
	newCount, err := s.GetMessageCount()
	if err != nil {
		return 0, err
	}
	if end := firstMsgIdx + arbutil.MessageIndex(len(messages)); newCount > end {
		newCount = end
	}
	if newCount <= firstMsgIdx {
		return 0, nil
	}
	// #nosec G115
	return int(newCount - firstMsgIdx), nil
}

func (s *TransactionStreamer) AddBroadcastMessages(feedMessages []*message.BroadcastFeedMessage) error {
	if len(feedMessages) == 0 {
		return nil
	}
	broadcastFirstMsgIdx, messages, err := parseBroadcastFeedMessages(feedMessages)
	if err != nil {
		return err
	}
	s.receivedFeedMessage.Store(true)

	s.insertionMutex.Lock()
	defer s.insertionMutex.Unlock()

	// Skip any messages already in the database
	// prevDelayedRead set to 0 because it's only used to compute the output prevDelayedRead which is not used here
	// Messages from feed are not confirmed, so confirmedMessageCount is 0 and confirmedReorg can be ignored
	numberOfDuplicates, feedReorg, oldMsg, err := s.countDuplicateMessages(broadcastFirstMsgIdx, messages, nil)
	if err != nil {
		return err
	}
	messages = messages[numberOfDuplicates:]
	broadcastFirstMsgIdx += arbutil.MessageIndex(numberOfDuplicates)
	if oldMsg != nil {
		s.logReorg(broadcastFirstMsgIdx, oldMsg, &messages[0].MessageWithMeta, false)
	}
	if len(messages) == 0 {
		// No new messages received
		return nil
	}

	if len(s.broadcasterQueuedMessages) == 0 || (feedReorg && !s.broadcasterQueuedMessagesActiveReorg) {
		// Empty cache or feed different from database, save current feed messages until confirmed L1 messages catch up.
		s.broadcasterQueuedMessages = messages
		s.broadcasterQueuedMessagesFirstMsgIdx.Store(uint64(broadcastFirstMsgIdx))
		s.broadcasterQueuedMessagesActiveReorg = feedReorg
	} else {
		broadcasterQueuedMessagesFirstMsgIdx := arbutil.MessageIndex(s.broadcasterQueuedMessagesFirstMsgIdx.Load())
		if broadcasterQueuedMessagesFirstMsgIdx >= broadcastFirstMsgIdx {
			// Feed messages older than cache
			s.broadcasterQueuedMessages = messages
			s.broadcasterQueuedMessagesFirstMsgIdx.Store(uint64(broadcastFirstMsgIdx))
			s.broadcasterQueuedMessagesActiveReorg = feedReorg
		} else if broadcasterQueuedMessagesFirstMsgIdx+arbutil.MessageIndex(len(s.broadcasterQueuedMessages)) == broadcastFirstMsgIdx {
			// Feed messages can be added directly to end of cache
			maxQueueSize := s.config().MaxBroadcasterQueueSize
			if maxQueueSize == 0 || len(s.broadcasterQueuedMessages) <= maxQueueSize {
				s.broadcasterQueuedMessages = append(s.broadcasterQueuedMessages, messages...)
			}
			broadcastFirstMsgIdx = broadcasterQueuedMessagesFirstMsgIdx
			// Do not change existing reorg state
		} else {
			if len(s.broadcasterQueuedMessages) > 0 {
				log.Warn(
					"broadcaster queue jumped positions",
					"queuedMessages", len(s.broadcasterQueuedMessages),
					"expectedNextIdx", broadcasterQueuedMessagesFirstMsgIdx+arbutil.MessageIndex(len(s.broadcasterQueuedMessages)),
					"gotIdx", broadcastFirstMsgIdx,
				)
			}
			s.broadcasterQueuedMessages = messages
			s.broadcasterQueuedMessagesFirstMsgIdx.Store(uint64(broadcastFirstMsgIdx))
			s.broadcasterQueuedMessagesActiveReorg = feedReorg
		}
	}

	if s.broadcasterQueuedMessagesActiveReorg || len(s.broadcasterQueuedMessages) == 0 {
		// Broadcaster never triggered reorg or no messages to add
		return nil
	}

	if broadcastFirstMsgIdx > 0 {
		_, err := s.GetMessage(broadcastFirstMsgIdx - 1)
		if err != nil {
			if !rawdb.IsDbErrNotFound(err) {
				return err
			}
			// Message before current message doesn't exist in database, so don't add current messages yet
			return nil
		}
	}

	oldMessages, err := s.addMessagesAndEndBatchImpl(broadcastFirstMsgIdx, false, nil, nil)
	if err != nil {
		return fmt.Errorf("error adding pending broadcaster messages: %w", err)
	}

	s.resequenceReorgedMessages(oldMessages)

	return nil
}

// AddFakeInitMessage should only be used for testing or running a local dev node
func (s *TransactionStreamer) AddFakeInitMessage(ctx context.Context) error {
	chainConfigJson, err := json.Marshal(s.chainConfig)
	if err != nil {
		return fmt.Errorf("failed to serialize chain config: %w", err)
	}
	chainIdBytes := arbmath.U256Bytes(s.chainConfig.ChainID)
	msg := append(append(chainIdBytes, 0), chainConfigJson...)
	return s.AddMessages(ctx, 0, false, []arbostypes.MessageWithMetadata{{
		Message: &arbostypes.L1IncomingMessage{
			Header: &arbostypes.L1IncomingMessageHeader{
				Kind:      arbostypes.L1MessageType_Initialize,
				RequestId: &common.Hash{},
				L1BaseFee: common.Big0,
			},
			L2msg: msg,
		},
		DelayedMessagesRead: 1,
	}}, nil)
}

// Used in redis tests
func (s *TransactionStreamer) GetMessageCountSync(t *testing.T) (arbutil.MessageIndex, error) {
	s.insertionMutex.Lock()
	defer s.insertionMutex.Unlock()
	return s.GetMessageCount()
}

// RunAsSequencingTurnForTest runs fn under the locks triggerSequencing holds, so a test that sequences
// a block itself can't run between the sequencer staging a block and consensus committing it.
func (s *TransactionStreamer) RunAsSequencingTurnForTest(_ *testing.T, fn func()) {
	s.insertionMutex.Lock()
	defer s.insertionMutex.Unlock()
	s.blockProductionMutex.Lock()
	defer s.blockProductionMutex.Unlock()
	fn()
}

func endBatch(batch ethdb.Batch) error {
	if batch == nil {
		return nil
	}
	return batch.Write()
}

func (s *TransactionStreamer) AddMessagesAndEndBatch(ctx context.Context, firstMsgIdx arbutil.MessageIndex, messagesAreConfirmed bool, messages []arbostypes.MessageWithMetadata, blockMetadataArr []common.BlockMetadata, batch ethdb.Batch) error {
	messagesWithBlockInfo := make([]arbostypes.MessageWithMetadataAndBlockInfo, 0, len(messages))
	for _, message := range messages {
		messagesWithBlockInfo = append(messagesWithBlockInfo, arbostypes.MessageWithMetadataAndBlockInfo{
			MessageWithMeta: message,
			BlockHash:       nil,
			BlockMetadata:   nil,
		})
	}

	if len(blockMetadataArr) == len(messagesWithBlockInfo) {
		for i, blockMetadata := range blockMetadataArr {
			messagesWithBlockInfo[i].BlockMetadata = blockMetadata
		}
	} else if len(blockMetadataArr) > 0 {
		return fmt.Errorf("size of blockMetadata array doesn't match the size of messages array. lockMetadataArrSize: %d, messagesSize: %d", len(blockMetadataArr), len(messages))
	}

	if messagesAreConfirmed {
		// Trim confirmed messages from l1pricedataCache
		_, err := s.execClient.MarkFeedStart(firstMsgIdx + arbutil.MessageIndex(len(messages))).Await(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Warn("TransactionStreamer: failed to mark feed start", "firstMsgIdx", firstMsgIdx, "err", err)
		}
		s.reorgMutex.RLock()
		numberOfDuplicates, _, _, err := s.countDuplicateMessages(firstMsgIdx, messagesWithBlockInfo, nil)
		s.reorgMutex.RUnlock()
		if err != nil {
			return err
		}
		if numberOfDuplicates == uint64(len(messages)) {
			return endBatch(batch)
		}
		// can't keep reorg lock when catching insertionMutex.
		// we have to re-evaluate all messages
		// happy cases for confirmed messages:
		// 1: were previously in feed. We saved work
		// 2: are new (syncing). We wasted very little work.
	}

	s.insertionMutex.Lock()
	defer s.insertionMutex.Unlock()

	oldMessages, err := s.addMessagesAndEndBatchImpl(firstMsgIdx, messagesAreConfirmed, messagesWithBlockInfo, batch)
	if err != nil {
		return err
	}
	s.resequenceReorgedMessages(oldMessages)

	return nil
}

func (s *TransactionStreamer) getPrevPrevDelayedRead(msgIdx arbutil.MessageIndex) (uint64, error) {
	var prevDelayedRead uint64
	if msgIdx > 0 {
		prevMsg, err := s.GetMessage(msgIdx - 1)
		if err != nil {
			return 0, fmt.Errorf("failed to get previous message for msgIdx %d: %w", msgIdx, err)
		}
		prevDelayedRead = prevMsg.DelayedMessagesRead
	}

	return prevDelayedRead, nil
}

// messages are considered identical, the only difference is one has other gas fields but they dont disagree
func consideredIdentical(incoming, current *arbostypes.MessageWithMetadata) bool {
	if current.Message == nil {
		return false
	}
	if !(incoming.Message.IsBatchGasFieldsMissing() || current.Message.IsBatchGasFieldsMissing()) {
		return false
	}

	// compare gas fields if they exist
	if current.Message.BatchDataStats != nil && incoming.Message.BatchDataStats != nil {
		if current.Message.BatchDataStats.Length != incoming.Message.BatchDataStats.Length {
			return false
		}
		if current.Message.BatchDataStats.NonZeros != incoming.Message.BatchDataStats.NonZeros {
			return false
		}
	}
	if current.Message.LegacyBatchGasCost != nil && incoming.Message.LegacyBatchGasCost != nil {
		if *current.Message.LegacyBatchGasCost != *incoming.Message.LegacyBatchGasCost {
			return false
		}
	}

	statsBkup := current.Message.BatchDataStats
	legacyBkup := current.Message.LegacyBatchGasCost
	defer func() {
		current.Message.BatchDataStats = statsBkup
		current.Message.LegacyBatchGasCost = legacyBkup
	}()
	current.Message.BatchDataStats = incoming.Message.BatchDataStats
	current.Message.LegacyBatchGasCost = incoming.Message.LegacyBatchGasCost
	return reflect.DeepEqual(current, incoming)
}

func (s *TransactionStreamer) countDuplicateMessages(
	msgIdx arbutil.MessageIndex,
	messages []arbostypes.MessageWithMetadataAndBlockInfo,
	batch *ethdb.Batch,
) (uint64, bool, *arbostypes.MessageWithMetadata, error) {
	var curMsg uint64
	for {
		if uint64(len(messages)) == curMsg {
			break
		}
		key := dbKey(schema.MessagePrefix, uint64(msgIdx))
		hasMessage, err := s.db.Has(key)
		if err != nil {
			return 0, false, nil, err
		}
		if !hasMessage {
			break
		}
		haveMessage, err := s.db.Get(key)
		if err != nil {
			return 0, false, nil, err
		}
		nextMessage := messages[curMsg]
		if nextMessage.MessageWithMeta.Message == nil || nextMessage.MessageWithMeta.Message.Header == nil {
			return 0, false, nil, fmt.Errorf("nil message or header at index %v", msgIdx)
		}
		nextMessage.MessageWithMeta.Message.ResetLegacyCostFromBatchStats()
		wantMessage, err := rlp.EncodeToBytes(nextMessage.MessageWithMeta)
		if err != nil {
			return 0, false, nil, err
		}
		if !bytes.Equal(haveMessage, wantMessage) {
			// Current message does not exactly match message in database
			var dbMessageParsed arbostypes.MessageWithMetadata

			if err := rlp.DecodeBytes(haveMessage, &dbMessageParsed); err != nil {
				log.Warn("TransactionStreamer: Reorg detected! (failed parsing db message)",
					"msgIdx", msgIdx,
					"err", err,
				)
				return curMsg, true, nil, nil
			}

			if consideredIdentical(&nextMessage.MessageWithMeta, &dbMessageParsed) {
				if batch != nil && nextMessage.MessageWithMeta.Message.BatchDataStats != nil {
					if *batch == nil {
						*batch = s.db.NewBatch()
					}
					if err := s.writeMessage(msgIdx, nextMessage, *batch); err != nil {
						return 0, false, nil, err
					}
				}
			} else {
				return curMsg, true, &dbMessageParsed, nil
			}
		}

		curMsg++
		msgIdx++
	}

	return curMsg, false, nil, nil
}

func (s *TransactionStreamer) logReorg(msgIdx arbutil.MessageIndex, dbMsg *arbostypes.MessageWithMetadata, newMsg *arbostypes.MessageWithMetadata, confirmed bool) {
	sendLog := confirmed
	if time.Now().After(s.nextAllowedFeedReorgLog) {
		sendLog = true
	}
	if sendLog {
		s.nextAllowedFeedReorgLog = time.Now().Add(time.Minute)
		log.Warn("TransactionStreamer: Reorg detected!",
			"confirmed", confirmed,
			"msgIdx", msgIdx,
			"got-delayed", newMsg.DelayedMessagesRead,
			"got-header", newMsg.Message.Header,
			"db-delayed", dbMsg.DelayedMessagesRead,
			"db-header", dbMsg.Message.Header,
		)
	}

}

func (s *TransactionStreamer) addMessagesAndEndBatchImpl(firstMsgIdx arbutil.MessageIndex, messagesAreConfirmed bool, messages []arbostypes.MessageWithMetadataAndBlockInfo, batch ethdb.Batch) ([]*arbostypes.MessageWithMetadata, error) {
	var confirmedReorg bool
	var oldMsg *arbostypes.MessageWithMetadata
	var lastDelayedRead uint64
	var hasNewConfirmedMessages bool
	var cacheClearLen int

	headMsgIdxAfterInsert := firstMsgIdx + arbutil.MessageIndex(len(messages))
	broadcastFirstMsgIdx := arbutil.MessageIndex(s.broadcasterQueuedMessagesFirstMsgIdx.Load())

	if messagesAreConfirmed {
		var numberOfDuplicates uint64
		var err error
		numberOfDuplicates, confirmedReorg, oldMsg, err = s.countDuplicateMessages(firstMsgIdx, messages, &batch)
		if err != nil {
			return nil, err
		}
		if numberOfDuplicates > 0 {
			lastDelayedRead = messages[numberOfDuplicates-1].MessageWithMeta.DelayedMessagesRead
			messages = messages[numberOfDuplicates:]
			firstMsgIdx += arbutil.MessageIndex(numberOfDuplicates)
		}
		if len(messages) > 0 {
			hasNewConfirmedMessages = true
		}
	}

	clearQueueOnSuccess := false
	if (s.broadcasterQueuedMessagesActiveReorg && firstMsgIdx <= broadcastFirstMsgIdx) ||
		(!s.broadcasterQueuedMessagesActiveReorg && broadcastFirstMsgIdx <= headMsgIdxAfterInsert) {
		// Active broadcast reorg and L1 messages at or before start of broadcast messages
		// Or no active broadcast reorg and broadcast messages start before or immediately after last L1 message
		if headMsgIdxAfterInsert >= broadcastFirstMsgIdx {
			// #nosec G115
			broadcastSliceIndex := int(headMsgIdxAfterInsert - broadcastFirstMsgIdx)
			messagesOldLen := len(messages)
			if broadcastSliceIndex < len(s.broadcasterQueuedMessages) {
				// Some cached feed messages can be used
				messages = append(messages, s.broadcasterQueuedMessages[broadcastSliceIndex:]...)
			}
			// This calculation gives the exact length of cache which was appended to messages
			cacheClearLen = broadcastSliceIndex + len(messages) - messagesOldLen
		}

		// L1 used or replaced broadcast cache items
		clearQueueOnSuccess = true
	}

	var feedReorg bool
	if !hasNewConfirmedMessages {
		var numberOfDuplicates uint64
		var err error
		numberOfDuplicates, feedReorg, oldMsg, err = s.countDuplicateMessages(firstMsgIdx, messages, nil)
		if err != nil {
			return nil, err
		}
		if numberOfDuplicates > 0 {
			lastDelayedRead = messages[numberOfDuplicates-1].MessageWithMeta.DelayedMessagesRead
			messages = messages[numberOfDuplicates:]
			firstMsgIdx += arbutil.MessageIndex(numberOfDuplicates)
		}
	}
	if oldMsg != nil {
		s.logReorg(firstMsgIdx, oldMsg, &messages[0].MessageWithMeta, confirmedReorg)
	}

	if feedReorg {
		// Never allow feed to reorg confirmed messages
		// Note that any remaining messages must be feed messages, so we're done here
		return nil, endBatch(batch)
	}

	if lastDelayedRead == 0 {
		var err error
		lastDelayedRead, err = s.getPrevPrevDelayedRead(firstMsgIdx)
		if err != nil {
			return nil, err
		}
	}

	// Validate delayed message counts of remaining messages
	for i, msg := range messages {
		// #nosec G115
		msgIdx := firstMsgIdx + arbutil.MessageIndex(i)
		diff := msg.MessageWithMeta.DelayedMessagesRead - lastDelayedRead
		if diff != 0 && diff != 1 {
			return nil, fmt.Errorf("attempted to insert jump from %v delayed messages read to %v delayed messages read at message index %v", lastDelayedRead, msg.MessageWithMeta.DelayedMessagesRead, msgIdx)
		}
		lastDelayedRead = msg.MessageWithMeta.DelayedMessagesRead
		if msg.MessageWithMeta.Message == nil {
			return nil, fmt.Errorf("attempted to insert nil message at index %v", msgIdx)
		}
	}

	var oldMessages []*arbostypes.MessageWithMetadata
	if confirmedReorg {
		reorgBatch := s.db.NewBatch()
		var err error
		oldMessages, err = s.addMessagesAndReorg(reorgBatch, firstMsgIdx, messages)
		if err != nil {
			return nil, err
		}
		if err := s.commitMessageCount(reorgBatch); err != nil {
			return nil, err
		}
	}
	if len(messages) == 0 {
		return oldMessages, endBatch(batch)
	}

	err := s.writeMessages(firstMsgIdx, messages, batch)
	if err != nil {
		return nil, err
	}

	if clearQueueOnSuccess {
		// Check if new messages were added at the end of cache, if they were, then dont remove those particular messages
		if len(s.broadcasterQueuedMessages) > cacheClearLen {
			s.broadcasterQueuedMessages = s.broadcasterQueuedMessages[cacheClearLen:]
			// #nosec G115
			s.broadcasterQueuedMessagesFirstMsgIdx.Store(uint64(broadcastFirstMsgIdx) + uint64(cacheClearLen))
		} else {
			s.broadcasterQueuedMessages = s.broadcasterQueuedMessages[:0]
			s.broadcasterQueuedMessagesFirstMsgIdx.Store(0)
		}
		s.broadcasterQueuedMessagesActiveReorg = false
	}

	return oldMessages, nil
}

func (s *TransactionStreamer) WriteSequencedMsg(sequencedMsg *execution.SequencedMsg) error {
	headMsgIdx, err := s.GetHeadMessageIndex()
	expectedMsgIdx := headMsgIdx + 1
	if errors.Is(err, ErrNoMessages) {
		expectedMsgIdx = 0
	} else if err != nil {
		return err
	}

	if sequencedMsg.MsgIdx != expectedMsgIdx {
		return fmt.Errorf("wrong msgIdx got %d expected %d", sequencedMsg.MsgIdx, expectedMsgIdx)
	}

	if s.coordinator != nil {
		if err := s.coordinator.SequencingMessage(sequencedMsg.MsgIdx, &sequencedMsg.MsgWithMeta, sequencedMsg.BlockMetadata); err != nil {
			return err
		}
	}

	msgWithBlockInfo := arbostypes.MessageWithMetadataAndBlockInfo{
		MessageWithMeta: sequencedMsg.MsgWithMeta,
		BlockHash:       &sequencedMsg.MsgResult.BlockHash,
		BlockMetadata:   sequencedMsg.BlockMetadata,
	}

	if err := s.writeMessages(sequencedMsg.MsgIdx, []arbostypes.MessageWithMetadataAndBlockInfo{msgWithBlockInfo}, nil); err != nil {
		return err
	}
	if s.trackBlockMetadataFrom == 0 || sequencedMsg.MsgIdx < s.trackBlockMetadataFrom {
		msgWithBlockInfo.BlockMetadata = nil
	}
	s.broadcastMessages([]arbostypes.MessageWithMetadataAndBlockInfo{msgWithBlockInfo}, sequencedMsg.MsgIdx)

	return nil
}

// PauseReorgs until a matching call to ResumeReorgs (may be called concurrently)
func (s *TransactionStreamer) PauseReorgs() {
	s.reorgMutex.RLock()
}

func (s *TransactionStreamer) ResumeReorgs() {
	s.reorgMutex.RUnlock()
}

func (s *TransactionStreamer) PopulateFeedBacklog() error {
	if s.broadcastServer == nil || s.batchDataProvider == nil {
		return nil
	}
	batchCount, err := s.batchDataProvider.GetBatchCount()
	if err != nil {
		return fmt.Errorf("error getting batch count: %w", err)
	}
	var startMessage arbutil.MessageIndex
	if batchCount >= 2 {
		// As in AddSequencerBatches, we want to keep the most recent batch's messages.
		// This prevents issues if a user's L1 is a bit behind or an L1 reorg occurs.
		// `batchCount - 2` is the index of the batch before the last batch.
		batchIndex := batchCount - 2
		startMessage, err = s.batchDataProvider.GetBatchMessageCount(batchIndex)
		if err != nil {
			return fmt.Errorf("error getting batch %v message count: %w", batchIndex, err)
		}
	}
	messageCount, err := s.GetMessageCount()
	if err != nil {
		return fmt.Errorf("error getting tx streamer message count: %w", err)
	}
	feedMessages := make([]*message.BroadcastFeedMessage, 0, arbmath.SaturatingUSub(messageCount, startMessage))
	for seqNum := startMessage; seqNum < messageCount; seqNum++ {
		message, err := s.GetMessage(seqNum)
		if err != nil {
			return fmt.Errorf("error getting message %v: %w", seqNum, err)
		}

		msgResult, err := s.ResultAtMessageIndex(seqNum)
		var blockHash *common.Hash
		if err == nil {
			blockHash = &msgResult.BlockHash
		}

		blockMetadata, err := s.BlockMetadataAtMessageIndex(seqNum)
		if err != nil {
			log.Warn("Error getting blockMetadata byte array from tx streamer", "err", err)
		}

		messageWithInfo := arbostypes.MessageWithMetadataAndBlockInfo{
			MessageWithMeta: *message,
			BlockHash:       blockHash,
			BlockMetadata:   blockMetadata,
		}
		feedMessage, err := s.broadcastServer.NewBroadcastFeedMessage(messageWithInfo, seqNum)
		if err != nil {
			return fmt.Errorf("error creating broadcast feed message %v: %w", seqNum, err)
		}
		feedMessages = append(feedMessages, feedMessage)
	}
	return s.broadcastServer.PopulateFeedBacklog(feedMessages)
}

func (s *TransactionStreamer) writeMessage(msgIdx arbutil.MessageIndex, msg arbostypes.MessageWithMetadataAndBlockInfo, batch ethdb.Batch) error {
	// write message with metadata
	key := dbKey(schema.MessagePrefix, uint64(msgIdx))
	msgBytes, err := rlp.EncodeToBytes(msg.MessageWithMeta)
	if err != nil {
		return err
	}
	if err := batch.Put(key, msgBytes); err != nil {
		return err
	}

	// write block hash
	blockHashDBVal := blockHashDBValue{
		BlockHash: msg.BlockHash,
	}
	key = dbKey(schema.BlockHashInputFeedPrefix, uint64(msgIdx))
	msgBytes, err = rlp.EncodeToBytes(blockHashDBVal)
	if err != nil {
		return err
	}
	if err := batch.Put(key, msgBytes); err != nil {
		return err
	}

	if s.trackBlockMetadataFrom != 0 && msgIdx >= s.trackBlockMetadataFrom {
		if msg.BlockMetadata != nil {
			// Only store non-nil BlockMetadata to db. In case of a reorg, we dont have to explicitly
			// clear out BlockMetadata of the reorged message, since those messages will be handled by s.reorg()
			// This also allows update of BatchGasCost in message without mistakenly erasing BlockMetadata
			key = dbKey(schema.BlockMetadataInputFeedPrefix, uint64(msgIdx))
			return batch.Put(key, msg.BlockMetadata)
		} else {
			// Mark that blockMetadata is missing only if it isn't already present. This check prevents unnecessary marking
			// when updating BatchGasCost or when adding messages from seq-coordinator redis that doesn't have block metadata
			prevBlockMetadata, err := s.BlockMetadataAtMessageIndex(msgIdx)
			if err != nil {
				return err
			}
			if prevBlockMetadata == nil {
				key = dbKey(schema.MissingBlockMetadataInputFeedPrefix, uint64(msgIdx))
				return batch.Put(key, nil)
			}
		}
	}
	return nil
}

func (s *TransactionStreamer) broadcastMessages(
	msgs []arbostypes.MessageWithMetadataAndBlockInfo,
	firstMsgIdx arbutil.MessageIndex,
) {
	if s.broadcastServer == nil {
		return
	}

	feedMsgs := make([]*message.BroadcastFeedMessage, 0, len(msgs))
	for i, msg := range msgs {
		idx := firstMsgIdx + arbutil.MessageIndex(i) // #nosec G115
		feedMsg, err := s.broadcastServer.NewBroadcastFeedMessage(msg, idx)
		if err != nil {
			log.Error("failed creating broadcast feed message", "msgIdx", idx, "err", err)
			return
		}
		feedMsgs = append(feedMsgs, feedMsg)
	}

	if err := s.broadcastServer.BroadcastFeedMessages(feedMsgs); err != nil {
		log.Error("failed broadcasting messages", "firstMsgIdx", firstMsgIdx, "err", err)
	}
}

// The mutex must be held, and firstMsgIdx must be the latest message count.
// `batch` may be nil, which initializes a new batch. The batch is closed out in this function.
func (s *TransactionStreamer) writeMessages(firstMsgIdx arbutil.MessageIndex, messages []arbostypes.MessageWithMetadataAndBlockInfo, batch ethdb.Batch) error {
	if s.syncTillMessage > 0 && firstMsgIdx > s.syncTillMessage {
		return broadcastclient.TransactionStreamerBlockCreationStopped
	}
	if batch == nil {
		batch = s.db.NewBatch()
	}
	for i, msg := range messages {
		// #nosec G115
		err := s.writeMessage(firstMsgIdx+arbutil.MessageIndex(i), msg, batch)
		if err != nil {
			return err
		}
	}

	err := setMessageCount(batch, firstMsgIdx+arbutil.MessageIndex(len(messages)))
	if err != nil {
		return err
	}
	if err := s.commitMessageCount(batch); err != nil {
		return err
	}

	select {
	case s.newMessageNotifier <- struct{}{}:
	default:
	}

	return nil
}

func (s *TransactionStreamer) BlockMetadataAtMessageIndex(msgIdx arbutil.MessageIndex) (common.BlockMetadata, error) {
	if s.trackBlockMetadataFrom == 0 || msgIdx < s.trackBlockMetadataFrom {
		return nil, nil
	}

	key := dbKey(schema.BlockMetadataInputFeedPrefix, uint64(msgIdx))
	blockMetadata, err := s.db.Get(key)
	if err != nil {
		if rawdb.IsDbErrNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return blockMetadata, nil
}

func (s *TransactionStreamer) ResultAtMessageIndex(msgIdx arbutil.MessageIndex) (*execution.MessageResult, error) {
	msgResult, err := s.loadResult(msgIdx)
	if err != nil {
		return nil, err
	}
	if msgResult != nil {
		return msgResult, nil
	}
	log.Debug(FailedToGetMsgResultFromDB, "msgIdx", msgIdx)

	ctx := context.Background()
	if s.Started() {
		ctx = s.GetContext()
	}
	msgResult, err = s.execClient.ResultAtMessageIndex(msgIdx).Await(ctx)
	if err != nil {
		return nil, err
	}
	// Stores result in Consensus DB in a best-effort manner
	batch := s.db.NewBatch()
	err = s.storeResult(msgIdx, *msgResult, batch)
	if err != nil {
		log.Warn("Failed to store result at ResultAtMessageIndex", "err", err)
		return msgResult, nil
	}
	err = batch.Write()
	if err != nil {
		log.Warn("Failed to store result at ResultAtMessageIndex", "err", err)
		return msgResult, nil
	}

	return msgResult, nil
}

// note: if rlp decoding of the loaded result fails, the error is ignored and nil result is returned
func (s *TransactionStreamer) loadResult(msgIdx arbutil.MessageIndex) (*execution.MessageResult, error) {
	key := dbKey(schema.MessageResultPrefix, uint64(msgIdx))
	data, err := s.db.Get(key)
	if err == nil {
		var msgResult execution.MessageResult
		err = rlp.DecodeBytes(data, &msgResult)
		if err == nil {
			return &msgResult, nil
		}
		log.Error("Failed to decode rlp of MessageResult loaded from database", "msgIdx", msgIdx, "err", err)
		return nil, nil
	} else if !rawdb.IsDbErrNotFound(err) {
		return nil, err
	}
	return nil, nil
}

// Returns false to halt processing of this message when the feed's block
// hash disagrees with ours and ShutdownOnBlockhashMismatch is set.
// With Dangerous.CheckStoredResultBlockhash set, also halts on a mismatching stored result.
func (s *TransactionStreamer) checkResult(msgIdx arbutil.MessageIndex, msgResult *execution.MessageResult, msgAndBlockInfo *arbostypes.MessageWithMetadataAndBlockInfo) bool {
	if s.config().Dangerous.CheckStoredResultBlockhash && !s.checkResultAgainstStored(msgIdx, msgResult) {
		return false
	}
	return s.checkResultAgainstFeed(msgIdx, msgResult, msgAndBlockInfo)
}

func (s *TransactionStreamer) checkResultAgainstFeed(msgIdx arbutil.MessageIndex, msgResult *execution.MessageResult, msgAndBlockInfo *arbostypes.MessageWithMetadataAndBlockInfo) bool {
	if msgAndBlockInfo.BlockHash == nil {
		return true
	}
	if msgResult.BlockHash == *msgAndBlockInfo.BlockHash {
		return true
	}
	log.Error(
		BlockHashFromFeedMismatchLogMsg,
		"msgIdx", msgIdx,
		"expected", msgAndBlockInfo.BlockHash,
		"actual", msgResult.BlockHash,
	)
	if s.config().ShutdownOnBlockhashMismatch {
		log.Error("refusing to process further messages due to block hash mismatch with feed; to override (only if you trust local execution over the feed), set --node.transaction-streamer.shutdown-on-blockhash-mismatch=false")
		s.fatalErrChan <- fmt.Errorf("%s: msgIdx: %d, expectedHash: %v actualHash: %v", BlockHashFromFeedMismatchLogMsg, msgIdx, msgAndBlockInfo.BlockHash, msgResult.BlockHash)
		return false
	}
	s.markMismatchedBlockMetadataMissing(msgIdx, msgAndBlockInfo)
	return true
}

// note: missing stored result is considered fatal error
func (s *TransactionStreamer) checkResultAgainstStored(msgIdx arbutil.MessageIndex, msgResult *execution.MessageResult) bool {
	storedResult, err := s.loadResult(msgIdx)
	if err != nil {
		log.Error("Error when loading stored result", "err", err)
		s.fatalErrChan <- fmt.Errorf("Error when loading stored result: %w", err)
		return false
	}
	if storedResult == nil {
		log.Warn("check-stored-result-blockhash is set, but couldn't load result for the message index", "msgIdx", msgIdx)
		return true
	}
	if msgResult.BlockHash == storedResult.BlockHash {
		return true
	}
	log.Error(
		BlockHashFromStoredResultMismatchLogMsg,
		"msgIdx", msgIdx,
		"expected", storedResult.BlockHash,
		"actual", msgResult.BlockHash,
	)
	s.fatalErrChan <- fmt.Errorf("%s: msgIdx: %d, expectedHash: %v actualHash: %v", BlockHashFromStoredResultMismatchLogMsg, msgIdx, storedResult.BlockHash, msgResult.BlockHash)
	return false
}

// Best-effort: failures are swallowed because the caller is on the override
// path and wants execution to continue regardless.
func (s *TransactionStreamer) markMismatchedBlockMetadataMissing(msgIdx arbutil.MessageIndex, msgAndBlockInfo *arbostypes.MessageWithMetadataAndBlockInfo) {
	if msgAndBlockInfo.BlockMetadata == nil || s.trackBlockMetadataFrom == 0 || msgIdx < s.trackBlockMetadataFrom {
		return
	}
	batch := s.db.NewBatch()
	if err := batch.Delete(dbKey(schema.BlockMetadataInputFeedPrefix, uint64(msgIdx))); err != nil {
		log.Error("error deleting blockMetadata of block whose BlockHash from feed doesn't match locally computed hash", "msgIdx", msgIdx, "err", err)
		return
	}
	if err := batch.Put(dbKey(schema.MissingBlockMetadataInputFeedPrefix, uint64(msgIdx)), nil); err != nil {
		log.Error("error marking deleted blockMetadata as missing in consensusDB for a block whose BlockHash from feed doesn't match locally computed hash", "msgIdx", msgIdx, "err", err)
		return
	}
	if err := batch.Write(); err != nil {
		log.Error("error writing batch that deletes blockMetadata of the block whose BlockHash from feed doesn't match locally computed hash", "msgIdx", msgIdx, "err", err)
	}
}

func (s *TransactionStreamer) storeResult(
	msgIdx arbutil.MessageIndex,
	msgResult execution.MessageResult,
	batch ethdb.Batch,
) error {
	msgResultBytes, err := rlp.EncodeToBytes(msgResult)
	if err != nil {
		return err
	}
	key := dbKey(schema.MessageResultPrefix, uint64(msgIdx))
	return batch.Put(key, msgResultBytes)
}

// logReadMessageErr logs a message-read failure from ExecuteNextMsg. For
// AccumulatorNotFoundErr it routes through accNotFoundErrHandler so the level
// decays Debug → Warn → Error as the error persists, with a description that
// points at the inbox tracker. All other failures (DB, RLP, data-hash
// mismatch, etc.) are logged at Error under the generic "failed to readMessage".
func (s *TransactionStreamer) logReadMessageErr(err error, msgIdx arbutil.MessageIndex) {
	msg := "ExecuteNextMsg failed to readMessage"
	if errors.Is(err, AccumulatorNotFoundErr) {
		msg = "ExecuteNextMsg waiting for inbox tracker to index batch referenced by message; usually transient while the parent-chain reader catches up"
	}
	s.accNotFoundErrHandler.LogLevel(err, log.Error)(msg, "err", err, "msgIdx", msgIdx)
}

// exposed for testing
// return value: true if should be called again immediately
func (s *TransactionStreamer) ExecuteNextMsg(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	if !s.blockProductionMutex.TryLock() {
		return false
	}
	defer s.blockProductionMutex.Unlock()
	start := time.Now()

	prevHeadMsgIdx := s.prevHeadMsgIdx
	consensusHeadMsgIdx, err := s.GetHeadMessageIndex()
	if errors.Is(err, ErrNoMessages) {
		return false
	} else if err != nil {
		log.Error("ExecuteNextMsg failed to get consensus head msg index", "err", err)
		return false
	}
	s.prevHeadMsgIdx = &consensusHeadMsgIdx

	execHeadMsgIdx, err := s.execClient.HeadMessageIndex().Await(ctx)
	if err != nil {
		log.Error("ExecuteNextMsg failed to get exec engine head message index", "err", err)
		return false
	}

	if execHeadMsgIdx >= consensusHeadMsgIdx ||
		(s.syncTillMessage > 0 && execHeadMsgIdx >= s.syncTillMessage) {
		return false
	}
	msgIdxToExecute := execHeadMsgIdx + 1

	msgAndBlockInfo, err := s.getMessageWithMetadataAndBlockInfo(msgIdxToExecute)
	if err != nil {
		s.logReadMessageErr(err, msgIdxToExecute)
		return false
	}
	var msgForPrefetch *arbostypes.MessageWithMetadata
	if msgIdxToExecute+1 <= consensusHeadMsgIdx {
		msg, err := s.GetMessage(msgIdxToExecute + 1)
		if err != nil {
			s.logReadMessageErr(err, msgIdxToExecute+1)
			return false
		}
		msgForPrefetch = msg
	}
	// Reset on the success path: a later AccumulatorNotFoundErr should start a
	// fresh throttle window, not reuse a stale FirstOccurrence.
	s.accNotFoundErrHandler.Reset()
	msgResult, err := s.execClient.DigestMessage(msgIdxToExecute, &msgAndBlockInfo.MessageWithMeta, msgForPrefetch).Await(ctx)
	if err != nil {
		logger := log.Warn
		if (prevHeadMsgIdx == nil) || (*prevHeadMsgIdx < consensusHeadMsgIdx) {
			logger = log.Debug
		}
		logger("ExecuteNextMsg failed to send message to execEngine", "err", err, "msgIdxToExecute", msgIdxToExecute)
		return false
	}

	if !s.checkResult(msgIdxToExecute, msgResult, msgAndBlockInfo) {
		return false
	}

	batch := s.db.NewBatch()
	err = s.storeResult(msgIdxToExecute, *msgResult, batch)
	if err != nil {
		log.Error("ExecuteNextMsg failed to store result", "err", err)
		return false
	}
	err = batch.Write()
	if err != nil {
		log.Error("ExecuteNextMsg failed to store result", "err", err)
		return false
	}

	msgWithBlockInfo := arbostypes.MessageWithMetadataAndBlockInfo{
		MessageWithMeta: msgAndBlockInfo.MessageWithMeta,
		BlockHash:       &msgResult.BlockHash,
		BlockMetadata:   msgAndBlockInfo.BlockMetadata,
	}
	s.broadcastMessages([]arbostypes.MessageWithMetadataAndBlockInfo{msgWithBlockInfo}, msgIdxToExecute)

	messageTimer.Update(time.Since(start).Nanoseconds())

	return msgIdxToExecute+1 <= consensusHeadMsgIdx
}

func (s *TransactionStreamer) executeMessages(ctx context.Context, ignored struct{}) time.Duration {
	if s.ExecuteNextMsg(ctx) {
		return 0
	}
	return s.config().ExecuteMessageLoopDelay
}

// backfillTrackersForMissingBlockMetadata adds schema.MissingBlockMetadataInputFeedPrefix to block numbers whose blockMetadata status
// isn't yet tracked. If a node is started with new value for trackBlockMetadataFrom that is lower than the current, then this
// function adds the missing trackers so that bulk BlockMetadataFetcher can fill in the gaps.
func (s *TransactionStreamer) backfillTrackersForMissingBlockMetadata(ctx context.Context) {
	if s.trackBlockMetadataFrom == 0 {
		return
	}
	msgCount, err := s.GetMessageCount()
	if err != nil {
		log.Error("Error getting message count from consensusDB", "err", err)
		return
	}
	if s.trackBlockMetadataFrom >= msgCount {
		return // We dont need to back fill if trackBlockMetadataFrom is in the future
	}

	wasKeyFound := func(pos uint64) bool {
		searchWithPrefix := func(prefix []byte) bool {
			key := dbKey(prefix, pos)
			_, err := s.db.Get(key)
			if err == nil {
				return true
			}
			if !rawdb.IsDbErrNotFound(err) {
				log.Error("Error reading key in consensusDB while back-filling trackers for missing blockMetadata", "key", key, "err", err)
			}
			return false
		}
		return searchWithPrefix(schema.BlockMetadataInputFeedPrefix) || searchWithPrefix(schema.MissingBlockMetadataInputFeedPrefix)
	}

	start := s.trackBlockMetadataFrom
	if wasKeyFound(uint64(start)) {
		return // back-filling not required
	}
	finish := msgCount - 1
	for start < finish {
		mid := (start + finish + 1) / 2
		if wasKeyFound(uint64(mid)) {
			finish = mid - 1
		} else {
			start = mid
		}
	}
	lastNonExistent := start

	// We back-fill in reverse to avoid fragmentation in case of any failures
	batch := s.db.NewBatch()
	for i := lastNonExistent; i >= s.trackBlockMetadataFrom; i-- {
		if err := batch.Put(dbKey(schema.MissingBlockMetadataInputFeedPrefix, uint64(i)), nil); err != nil {
			log.Error("Error marking blockMetadata as missing while back-filling", "pos", i, "err", err)
			return
		}
		// If we reached the ideal batch size, commit and reset
		if batch.ValueSize() >= ethdb.IdealBatchSize {
			if err := batch.Write(); err != nil {
				log.Error("Error writing batch with missing trackers to db while back-filling", "err", err)
				return
			}
			batch.Reset()
		}
	}
	if err := batch.Write(); err != nil {
		log.Error("Error writing batch with missing trackers to db while back-filling", "err", err)
	}
}

func (s *TransactionStreamer) triggerSequencing(ctx context.Context) time.Duration {
	startSequencingTime := time.Now()

	s.insertionMutex.Lock()
	defer s.insertionMutex.Unlock()

	execSequencer := s.execSequencer.Unwrap()

	if !execSequencer.IsActive() {
		log.Debug("Sequencer is not active, not sequencing")
		return 10 * time.Millisecond
	}

	s.blockProductionMutex.Lock()
	defer s.blockProductionMutex.Unlock()

	if !s.execHeadMatchesConsensusHead(ctx) {
		// Yield to executeMessages/ExecuteNextMsg: sequencing now would build a
		// block at a msgIdx consensus already holds and fail its txs.
		return s.config().ExecuteMessageLoopDelay
	}

	sequencedMsg, throttleWait := execSequencer.StartSequencing(ctx)

	// EndSequencing must be called exactly once after each StartSequencing,
	// whether or not a block was produced. A guarded defer guarantees that even a
	// panic in WriteSequencedMsg or AppendLastSequencedBlock still releases the
	// staged sequencing state and unblocks submitters waiting on their result
	// channels. endSequencingErr carries the WriteSequencedMsg failure (the only
	// error the sequencer acts on); all other paths leave it nil.
	var endSequencingErr error
	defer func() { execSequencer.EndSequencing(ctx, endSequencingErr) }()

	if sequencedMsg == nil {
		return time.Until(startSequencingTime.Add(throttleWait))
	}

	if err := s.WriteSequencedMsg(sequencedMsg); err != nil {
		log.Error("Error writing sequenced message", "err", err)
		endSequencingErr = err
		// A floor against hot-spinning on a persistent error, sized to give
		// executeMessages a full poll cycle with blockProductionMutex free to
		// catch exec up if the heads diverged.
		return s.config().ExecuteMessageLoopDelay
	}
	// The message is durably committed.
	// If the exec-chain append fails, exec heals by re-digesting the message via
	// ExecuteNextMsg, which the backoff below yields the blockProductionMutex to.
	// Popping the staged delayed message (in EndSequencing) while exec is still
	// on the old head means NextDelayedMessageNumber temporarily under-reports,
	// so the DelayedSequencer may re-enqueue a delayed message that is already
	// inside the durable msg. That duplicate is never sequenced twice: the
	// head-alignment check above blocks sequencing until exec digests the
	// durable msg, and the first delayed turn after that rejects the stale
	// entry and resets the delayed queue.
	if err := execSequencer.AppendLastSequencedBlock(); err != nil {
		log.Error("Error appending last sequenced block", "err", err)
		return s.config().ExecuteMessageLoopDelay
	}

	return time.Until(startSequencingTime.Add(throttleWait))
}

func (s *TransactionStreamer) execHeadMatchesConsensusHead(ctx context.Context) bool {
	execHeadMsgIdx, err := s.execClient.HeadMessageIndex().Await(ctx)
	if err != nil {
		log.Error("triggerSequencing failed to get exec engine head message index", "err", err)
		return false
	}
	consensusHeadMsgIdx, err := s.GetHeadMessageIndex()
	if errors.Is(err, ErrNoMessages) {
		if execHeadMsgIdx > 0 {
			log.Error("exec engine head is ahead of an empty consensus DB, not sequencing", "execHeadMsgIdx", execHeadMsgIdx)
			return false
		}
		// Exec already holds genesis, so a block sequenced now would have
		// msgIdx 1 while the empty consensus DB expects 0.
		s.emptyConsensusHandler.LogLevel(errConsensusEmpty, log.Error)("triggerSequencing waiting for the init message to reach the consensus DB")
		return false
	} else if err != nil {
		log.Error("triggerSequencing failed to get consensus head msg index", "err", err)
		return false
	}
	s.emptyConsensusHandler.Reset()
	if execHeadMsgIdx < consensusHeadMsgIdx {
		log.Debug("triggerSequencing waiting for exec engine to catch up to consensus head", "execHeadMsgIdx", execHeadMsgIdx, "consensusHeadMsgIdx", consensusHeadMsgIdx)
		return false
	}
	if execHeadMsgIdx > consensusHeadMsgIdx {
		log.Error("exec engine head is ahead of consensus head, not sequencing", "execHeadMsgIdx", execHeadMsgIdx, "consensusHeadMsgIdx", consensusHeadMsgIdx)
		return false
	}
	return true
}

func (s *TransactionStreamer) Start(ctxIn context.Context) error {
	s.StopWaiter.Start(ctxIn, s)
	if s.config().TrackBlockMetadataFrom != 0 {
		trackBlockMetadataFrom, err := arbutil.BlockNumberToMessageIndex(s.config().TrackBlockMetadataFrom, s.chainConfig.ArbitrumChainParams.GenesisBlockNum)
		if err != nil {
			return err
		}
		s.trackBlockMetadataFrom = trackBlockMetadataFrom
	}
	if s.config().SyncTillBlock != 0 {
		syncTillMessage, err := arbutil.BlockNumberToMessageIndex(s.config().SyncTillBlock, s.chainConfig.ArbitrumChainParams.GenesisBlockNum)
		if err != nil {
			return err
		}
		s.syncTillMessage = syncTillMessage
		msgCount, err := s.GetMessageCount()
		if err == nil && msgCount >= s.syncTillMessage {
			log.Info("Node has all messages", "sync-till-block", s.config().SyncTillBlock)
		}
	}
	s.LaunchThread(s.backfillTrackersForMissingBlockMetadata)
	if s.execSequencer.IsSome() {
		s.CallIteratively(s.triggerSequencing)
	}
	return stopwaiter.CallIterativelyWith[struct{}](&s.StopWaiterSafe, s.executeMessages, s.newMessageNotifier)
}
