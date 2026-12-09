// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbnode

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/spf13/pflag"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/broadcastclient"
	"github.com/offchainlabs/nitro/execution"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/contracts"
	"github.com/offchainlabs/nitro/util/redisutil"
	"github.com/offchainlabs/nitro/util/signature"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

var (
	isActiveSequencer = metrics.NewRegisteredGauge("arb/sequencer/active", nil)
	// isLiveSequencer is 1 while this sequencer's liveliness key is published to
	// Redis and not released, i.e. it is a candidate for the chosen lockout.
	isLiveSequencer = metrics.NewRegisteredGauge("arb/sequencer/live", nil)
	// sequencerPriority is this sequencer's zero-based rank in the coordinator
	// priorities list (0 is the highest priority), or -1 if it isn't listed.
	// Unrelated to transaction priority (arb/sequencer/pga/tx/priority).
	sequencerPriority = metrics.NewRegisteredGauge("arb/sequencer/priority", nil)
)

type SeqCoordinator struct {
	stopwaiter.StopWaiter

	redisCoordinatorMutex sync.RWMutex
	redisCoordinator      *redisutil.RedisCoordinator
	newRedisCoordinator   *redisutil.RedisCoordinator
	prevRedisCoordinator  *redisutil.RedisCoordinator
	prevRedisMessageCount arbutil.MessageIndex

	sync             *SyncMonitor
	streamer         *TransactionStreamer
	sequencer        execution.ExecutionSequencer
	delayedSequencer *DelayedSequencer
	signer           *signature.SignVerify
	config           SeqCoordinatorConfig // warning: static, don't use for hot reloadable fields

	prevChosenSequencer  string
	reportedWantsLockout bool

	lockoutUntil atomic.Int64 // atomic

	wantsLockoutMutex sync.Mutex // manages access to acquireLockoutAndWriteMessage and generally the wants lockout key
	avoidLockout      int        // If > 0, prevents acquiring the lockout but not extending the lockout if no alternative sequencer wants the lockout. Protected by chosenUpdateMutex.

	redisErrors int // error counter, from workthread
}

type SeqCoordinatorConfig struct {
	Enable                bool          `koanf:"enable"`
	ChosenHealthcheckAddr string        `koanf:"chosen-healthcheck-addr"`
	RedisUrl              string        `koanf:"redis-url"`
	NewRedisUrl           string        `koanf:"new-redis-url"`
	RedisQuorumSize       uint64        `koanf:"redis-quorum-size"`
	LockoutDuration       time.Duration `koanf:"lockout-duration"`
	LockoutSpare          time.Duration `koanf:"lockout-spare"`
	SeqNumDuration        time.Duration `koanf:"seq-num-duration"`
	BlockMetadataDuration time.Duration `koanf:"block-metadata-duration"`
	UpdateInterval        time.Duration `koanf:"update-interval"`
	RetryInterval         time.Duration `koanf:"retry-interval"`
	HandoffTimeout        time.Duration `koanf:"handoff-timeout"`
	SafeShutdownDelay     time.Duration `koanf:"safe-shutdown-delay"`
	ReleaseRetries        int           `koanf:"release-retries"`
	// Max message per poll.
	MsgPerPoll          arbutil.MessageIndex       `koanf:"msg-per-poll"`
	MyUrl               string                     `koanf:"my-url"`
	DeleteFinalizedMsgs bool                       `koanf:"delete-finalized-msgs"`
	Signer              signature.SignVerifyConfig `koanf:"signer"`
}

func (c *SeqCoordinatorConfig) Url() string {
	if c.MyUrl == "" {
		return redisutil.INVALID_URL
	}
	return c.MyUrl
}

func SeqCoordinatorConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".enable", DefaultSeqCoordinatorConfig.Enable, "enable sequence coordinator")
	f.String(prefix+".redis-url", DefaultSeqCoordinatorConfig.RedisUrl, "the Redis URL to coordinate via")
	f.String(prefix+".new-redis-url", DefaultSeqCoordinatorConfig.NewRedisUrl, "switch to the new Redis URL to coordinate via")
	f.Uint64(prefix+".redis-quorum-size", DefaultSeqCoordinatorConfig.RedisQuorumSize, "the quorum size needed to qualify a redis GET as valid")
	f.String(prefix+".chosen-healthcheck-addr", DefaultSeqCoordinatorConfig.ChosenHealthcheckAddr, "if non-empty, launch an HTTP service binding to this address that returns status code 200 when chosen and 503 otherwise")
	f.Duration(prefix+".lockout-duration", DefaultSeqCoordinatorConfig.LockoutDuration, "duration to hold the sequencer lockout after acquiring it")
	f.Duration(prefix+".lockout-spare", DefaultSeqCoordinatorConfig.LockoutSpare, "time to subtract from lockout duration to ensure timely renewal")
	f.Duration(prefix+".seq-num-duration", DefaultSeqCoordinatorConfig.SeqNumDuration, "expiration duration for message count keys in Redis")
	f.Duration(prefix+".block-metadata-duration", DefaultSeqCoordinatorConfig.BlockMetadataDuration, "expiration duration for block metadata keys in Redis")
	f.Duration(prefix+".update-interval", DefaultSeqCoordinatorConfig.UpdateInterval, "interval between sequencer coordinator update attempts")
	f.Duration(prefix+".retry-interval", DefaultSeqCoordinatorConfig.RetryInterval, "interval to wait before retrying after an error")
	f.Duration(prefix+".handoff-timeout", DefaultSeqCoordinatorConfig.HandoffTimeout, "the maximum amount of time to spend waiting for another sequencer to accept the lockout when handing it off on shutdown or db compaction")
	f.Duration(prefix+".safe-shutdown-delay", DefaultSeqCoordinatorConfig.SafeShutdownDelay, "if non-zero will add delay after transferring control")
	f.Int(prefix+".release-retries", DefaultSeqCoordinatorConfig.ReleaseRetries, "the number of times to retry releasing the wants lockout and chosen one status on shutdown")
	f.Uint64(prefix+".msg-per-poll", uint64(DefaultSeqCoordinatorConfig.MsgPerPoll), "will only be marked as wanting the lockout if not too far behind")
	f.String(prefix+".my-url", DefaultSeqCoordinatorConfig.MyUrl, "url for this sequencer if it is the chosen")
	f.Bool(prefix+".delete-finalized-msgs", DefaultSeqCoordinatorConfig.DeleteFinalizedMsgs, "enable deleting of finalized messages from redis")
	signature.SignVerifyConfigAddOptions(prefix+".signer", f)
}

var DefaultSeqCoordinatorConfig = SeqCoordinatorConfig{
	Enable:                false,
	ChosenHealthcheckAddr: "",
	RedisUrl:              "",
	NewRedisUrl:           "",
	RedisQuorumSize:       1,
	LockoutDuration:       time.Minute,
	LockoutSpare:          30 * time.Second,
	SeqNumDuration:        10 * 24 * time.Hour,
	BlockMetadataDuration: 10 * 24 * time.Hour,
	UpdateInterval:        250 * time.Millisecond,
	HandoffTimeout:        30 * time.Second,
	SafeShutdownDelay:     5 * time.Second,
	ReleaseRetries:        4,
	RetryInterval:         50 * time.Millisecond,
	MsgPerPoll:            2000,
	MyUrl:                 redisutil.INVALID_URL,
	DeleteFinalizedMsgs:   true,
	Signer:                signature.DefaultSignVerifyConfig,
}

var TestSeqCoordinatorConfig = SeqCoordinatorConfig{
	Enable:                false,
	RedisUrl:              "",
	NewRedisUrl:           "",
	RedisQuorumSize:       1,
	LockoutDuration:       time.Second * 2,
	LockoutSpare:          time.Millisecond * 10,
	SeqNumDuration:        time.Minute * 10,
	BlockMetadataDuration: time.Minute * 10,
	UpdateInterval:        time.Millisecond * 10,
	HandoffTimeout:        time.Millisecond * 200,
	SafeShutdownDelay:     time.Millisecond * 100,
	ReleaseRetries:        4,
	RetryInterval:         time.Millisecond * 3,
	MsgPerPoll:            20,
	MyUrl:                 redisutil.INVALID_URL,
	DeleteFinalizedMsgs:   true,
	Signer:                signature.DefaultSignVerifyConfig,
}

func (c *SeqCoordinatorConfig) Validate() error {
	if !c.Enable {
		return nil
	}
	if c.RedisUrl == "" {
		return errors.New("seq-coordinator.redis-url is required when seq-coordinator is enabled")
	}
	return nil
}

func NewSeqCoordinator(
	dataSigner signature.DataSignerFunc,
	bpvalidator *contracts.AddressVerifier,
	streamer *TransactionStreamer,
	sequencer execution.ExecutionSequencer,
	sync *SyncMonitor,
	config SeqCoordinatorConfig,
) (*SeqCoordinator, error) {
	redisCoordinator, err := redisutil.NewRedisCoordinator(config.RedisUrl, config.RedisQuorumSize)
	if err != nil {
		return nil, err
	}
	var newRedisCoordinator *redisutil.RedisCoordinator
	if config.NewRedisUrl != "" {
		newRedisCoordinator, err = redisutil.NewRedisCoordinator(config.NewRedisUrl, config.RedisQuorumSize)
		if err != nil {
			return nil, err
		}
	}
	signer, err := signature.NewSignVerify(&config.Signer, dataSigner, bpvalidator)
	if err != nil {
		return nil, err
	}
	coordinator := &SeqCoordinator{
		redisCoordinator:    redisCoordinator,
		newRedisCoordinator: newRedisCoordinator,
		sync:                sync,
		streamer:            streamer,
		sequencer:           sequencer,
		config:              config,
		signer:              signer,
	}
	if err := streamer.SetSeqCoordinator(coordinator); err != nil {
		return nil, err
	}
	return coordinator, nil
}

func (c *SeqCoordinator) SetDelayedSequencer(delayedSequencer *DelayedSequencer) {
	if c.Started() {
		panic("trying to set delayed sequencer after start")
	}
	if c.delayedSequencer != nil {
		panic("trying to set delayed sequencer when already set")
	}
	c.delayedSequencer = delayedSequencer
}

func (c *SeqCoordinator) RedisCoordinator() *redisutil.RedisCoordinator {
	c.redisCoordinatorMutex.RLock()
	defer c.redisCoordinatorMutex.RUnlock()
	return c.redisCoordinator
}

func (c *SeqCoordinator) setRedisCoordinator(redisCoordinator *redisutil.RedisCoordinator) {
	c.redisCoordinatorMutex.Lock()
	defer c.redisCoordinatorMutex.Unlock()
	c.prevRedisCoordinator = c.redisCoordinator
	c.redisCoordinator = redisCoordinator
}

func StandaloneSeqCoordinatorInvalidateMsgIndex(ctx context.Context, redisClient redis.UniversalClient, keyConfig string, msgIndex arbutil.MessageIndex) error {
	signerConfig := signature.EmptySimpleHmacConfig
	if keyConfig == "" {
		signerConfig.Dangerous.DisableSignatureVerification = true
	} else {
		signerConfig.SigningKey = keyConfig
	}
	signer, err := signature.NewSimpleHmac(&signerConfig)
	if err != nil {
		return err
	}
	var msgIndexBytes [8]byte
	binary.BigEndian.PutUint64(msgIndexBytes[:], uint64(msgIndex))
	msg := []byte(redisutil.INVALID_VAL)
	sig, err := signer.SignMessage(msgIndexBytes[:], msg)
	if err != nil {
		return err
	}
	redisClient.Set(ctx, redisutil.MessageKeyFor(msgIndex), msg, DefaultSeqCoordinatorConfig.SeqNumDuration)
	redisClient.Set(ctx, redisutil.MessageSigKeyFor(msgIndex), sig, DefaultSeqCoordinatorConfig.SeqNumDuration)
	return nil
}

func atomicTimeWrite(addr *atomic.Int64, t time.Time) {
	asint64 := t.UnixMilli()
	addr.Store(asint64)
}

// notice: It is possible for two consecutive reads to get decreasing values. That shouldn't matter.
func atomicTimeRead(addr *atomic.Int64) time.Time {
	asint64 := addr.Load()
	return time.UnixMilli(asint64)
}

func execTestPipe(pipe redis.Pipeliner, ctx context.Context) error {
	cmders, err := pipe.Exec(ctx)
	if err != nil {
		return err
	}
	for _, cmder := range cmders {
		if err := cmder.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (c *SeqCoordinator) msgCountToSignedBytes(msgCount arbutil.MessageIndex) ([]byte, error) {
	var msgCountBytes [8]byte
	binary.BigEndian.PutUint64(msgCountBytes[:], uint64(msgCount))
	sig, err := c.signer.SignMessage(msgCountBytes[:])
	if err != nil {
		return nil, err
	}
	return append(sig, msgCountBytes[:]...), nil
}

func (c *SeqCoordinator) signedBytesToMsgCount(ctx context.Context, data []byte) (arbutil.MessageIndex, error) {
	datalen := len(data)
	if datalen < 8 {
		return 0, errors.New("msgcount value too short")
	}
	msgCountBytes := data[datalen-8:]
	sig := data[:datalen-8]
	err := c.signer.VerifySignature(ctx, sig, msgCountBytes)
	if err != nil {
		return 0, err
	}
	return arbutil.MessageIndex(binary.BigEndian.Uint64(msgCountBytes)), nil
}

// Acquires or refreshes the chosen one lockout and optionally writes a message into redis atomically.
func (c *SeqCoordinator) acquireLockoutAndWriteMessage(ctx context.Context, msgCountExpected, msgCountToWrite arbutil.MessageIndex, lastmsg *arbostypes.MessageWithMetadata, blockMetadata common.BlockMetadata) error {
	var messageData *string
	var messageSigData *string
	if lastmsg != nil {
		msgBytes, err := json.Marshal(lastmsg)
		if err != nil {
			return err
		}
		msgSig, err := c.signer.SignMessage(arbmath.UintToBytes(uint64(msgCountToWrite-1)), msgBytes)
		if err != nil {
			return err
		}
		if c.config.Signer.SymmetricSign {
			messageString := string(append(msgSig, msgBytes...))
			messageData = &messageString
		} else {
			messageString := string(msgBytes)
			sigString := string(msgSig)
			messageData = &messageString
			messageSigData = &sigString
		}
	}
	msgCountMsg, err := c.msgCountToSignedBytes(msgCountToWrite)
	if err != nil {
		return err
	}
	c.wantsLockoutMutex.Lock()
	defer c.wantsLockoutMutex.Unlock()
	setWantsLockout := c.avoidLockout <= 0
	lockoutUntil := time.Now().Add(c.config.LockoutDuration)
	err = c.RedisCoordinator().Client.Watch(ctx, func(tx *redis.Tx) error {
		current, err := tx.Get(ctx, redisutil.CHOSENSEQ_KEY).Result()
		var wasEmpty bool
		if errors.Is(err, redis.Nil) {
			wasEmpty = true
			err = nil
		}
		if err != nil {
			return err
		}
		if !wasEmpty && (current != c.config.Url()) {
			return fmt.Errorf("%w: failed to catch lock. redis shows chosen: %s", execution.ErrRetrySequencer, current)
		}
		if wasEmpty && !setWantsLockout {
			return fmt.Errorf("%w: avoiding the lockout", execution.ErrRetrySequencer)
		}
		remoteMsgCount, err := c.getRemoteMsgCountImpl(ctx, tx)
		if err != nil {
			return err
		}
		if remoteMsgCount > msgCountExpected {
			if messageData == nil && c.CurrentlyChosen() {
				// this was called from update(), while msgCount was changed by a call from SequencingMessage
				// no need to do anything
				return nil
			}
			log.Info("coordinator failed to become main", "expected", msgCountExpected, "found", remoteMsgCount, "message is nil?", messageData == nil)
			return fmt.Errorf("%w: failed to catch lock. expected msg %d found %d", execution.ErrRetrySequencer, msgCountExpected, remoteMsgCount)
		}
		pipe := tx.TxPipeline()
		initialDuration := c.config.LockoutDuration
		if initialDuration < 2*time.Second {
			initialDuration = 2 * time.Second
		}
		if wasEmpty {
			pipe.Set(ctx, redisutil.CHOSENSEQ_KEY, c.config.Url(), initialDuration)
		}
		pipe.Set(ctx, redisutil.MSG_COUNT_KEY, msgCountMsg, c.config.SeqNumDuration)
		if messageData != nil {
			pipe.Set(ctx, redisutil.MessageKeyFor(msgCountToWrite-1), *messageData, c.config.SeqNumDuration)
			if messageSigData != nil {
				pipe.Set(ctx, redisutil.MessageSigKeyFor(msgCountToWrite-1), *messageSigData, c.config.SeqNumDuration)
			}
		}
		if blockMetadata != nil {
			pipe.Set(ctx, redisutil.BlockMetadataKeyFor(msgCountToWrite-1), string(blockMetadata), c.config.BlockMetadataDuration)
		}
		pipe.PExpireAt(ctx, redisutil.CHOSENSEQ_KEY, lockoutUntil)
		if setWantsLockout {
			myWantsLockoutKey := redisutil.WantsLockoutKeyFor(c.config.Url())
			pipe.Set(ctx, myWantsLockoutKey, redisutil.WANTS_LOCKOUT_VAL, initialDuration)
			pipe.PExpireAt(ctx, myWantsLockoutKey, lockoutUntil)
		}
		err = execTestPipe(pipe, ctx)
		if errors.Is(err, redis.TxFailedErr) {
			return fmt.Errorf("%w: failed to catch sequencer lock", execution.ErrRetrySequencer)
		}
		if err != nil {
			return fmt.Errorf("chosen sequencer failed to update redis: %w", err)
		}
		return nil
	}, redisutil.CHOSENSEQ_KEY, redisutil.MSG_COUNT_KEY)

	if err != nil {
		return err
	}
	if setWantsLockout {
		c.reportedWantsLockout = true
		isLiveSequencer.Update(1)
	}
	isActiveSequencer.Update(1)
	activeUntil := lockoutUntil.Add(-c.config.LockoutSpare)
	atomicTimeWrite(&c.lockoutUntil, activeUntil)
	if c.sequencer != nil {
		c.sequencer.SetActiveUntil(activeUntil)
	}
	return nil
}

func (c *SeqCoordinator) getRemoteFinalizedMsgCount(ctx context.Context) (arbutil.MessageIndex, error) {
	resStr, err := c.RedisCoordinator().Client.Get(ctx, redisutil.FINALIZED_MSG_COUNT_KEY).Result()
	if err != nil {
		return 0, err
	}
	return c.signedBytesToMsgCount(ctx, []byte(resStr))
}

func (c *SeqCoordinator) getRemoteMsgCountImpl(ctx context.Context, r redis.Cmdable) (arbutil.MessageIndex, error) {
	resStr, err := r.Get(ctx, redisutil.MSG_COUNT_KEY).Result()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return c.signedBytesToMsgCount(ctx, []byte(resStr))
}

func (c *SeqCoordinator) GetRemoteMsgCount() (arbutil.MessageIndex, error) {
	return c.getRemoteMsgCountImpl(c.GetContext(), c.RedisCoordinator().Client)
}

func (c *SeqCoordinator) wantsLockoutUpdate(ctx context.Context, client redis.UniversalClient) error {
	c.wantsLockoutMutex.Lock()
	defer c.wantsLockoutMutex.Unlock()
	return c.wantsLockoutUpdateWithMutex(ctx, client)
}

// Requires the caller hold the wantsLockoutMutex
func (c *SeqCoordinator) wantsLockoutUpdateWithMutex(ctx context.Context, client redis.UniversalClient) error {
	if c.avoidLockout > 0 {
		return nil
	}
	myWantsLockoutKey := redisutil.WantsLockoutKeyFor(c.config.Url())
	wantsLockoutUntil := time.Now().Add(c.config.LockoutDuration)
	pipe := client.TxPipeline()
	initialDuration := c.config.LockoutDuration
	if initialDuration < 2*time.Second {
		initialDuration = 2 * time.Second
	}
	pipe.Set(ctx, myWantsLockoutKey, redisutil.WANTS_LOCKOUT_VAL, initialDuration)
	pipe.PExpireAt(ctx, myWantsLockoutKey, wantsLockoutUntil)
	err := execTestPipe(pipe, ctx)
	if err != nil {
		return fmt.Errorf("failed to update wants lockout key in redis: %w", err)
	}
	c.reportedWantsLockout = true
	isLiveSequencer.Update(1)
	return nil
}

func (c *SeqCoordinator) CurrentChosenSequencer(ctx context.Context) (string, error) {
	current, err := c.RedisCoordinator().Client.Get(ctx, redisutil.CHOSENSEQ_KEY).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return current, err
}

func (c *SeqCoordinator) chosenOneRelease(ctx context.Context) error {
	atomicTimeWrite(&c.lockoutUntil, time.Time{})
	if c.sequencer != nil {
		c.sequencer.SetActiveUntil(time.Time{})
	}
	isActiveSequencer.Update(0)
	releaseErr := c.RedisCoordinator().Client.Watch(ctx, func(tx *redis.Tx) error {
		current, err := tx.Get(ctx, redisutil.CHOSENSEQ_KEY).Result()
		if errors.Is(err, redis.Nil) {
			return nil
		}
		if err != nil {
			return err
		}
		if current != c.config.Url() {
			return nil
		}
		pipe := tx.TxPipeline()
		pipe.Del(ctx, redisutil.CHOSENSEQ_KEY)
		err = execTestPipe(pipe, ctx)
		if err != nil {
			return fmt.Errorf("chosen sequencer failed to update redis: %w", err)
		}
		return nil
	}, redisutil.CHOSENSEQ_KEY)
	if releaseErr == nil {
		return nil
	}
	// got error - was it still released?
	current, err := c.CurrentChosenSequencer(ctx)
	if err != nil {
		log.Warn("unable to verify sequencer release status due to Redis error", "err", err)
		return releaseErr
	}
	if current != c.config.Url() {
		return nil
	}
	return releaseErr
}

func (c *SeqCoordinator) wantsLockoutRelease(ctx context.Context) error {
	c.wantsLockoutMutex.Lock()
	defer c.wantsLockoutMutex.Unlock()
	if !c.reportedWantsLockout {
		return nil
	}
	c.redisCoordinatorMutex.RLock()
	current, switchPending := c.redisCoordinator, c.newRedisCoordinator != nil && c.prevRedisCoordinator == nil
	c.redisCoordinatorMutex.RUnlock()
	if err := c.deleteWantsLockoutKey(ctx, current.Client); err != nil {
		return err
	}
	c.reportedWantsLockout = false
	isLiveSequencer.Update(0)
	if switchPending {
		// The key expires after the lockout duration, so an unreachable new redis mustn't fail the
		// release or hold `wantsLockoutMutex` for long.
		delCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := c.deleteWantsLockoutKey(delCtx, c.newRedisCoordinator.Client); err != nil {
			log.Warn("failed to release wants lockout key on the new redis", "myUrl", c.config.Url(), "err", err)
		}
	}
	return nil
}

func (c *SeqCoordinator) deleteWantsLockoutKey(ctx context.Context, client redis.UniversalClient) error {
	myWantsLockoutKey := redisutil.WantsLockoutKeyFor(c.config.Url())
	releaseErr := client.Del(ctx, myWantsLockoutKey).Err()
	if releaseErr != nil {
		// got error - was it still deleted?
		readErr := client.Get(ctx, myWantsLockoutKey).Err()
		if !errors.Is(readErr, redis.Nil) {
			return releaseErr
		}
	}
	return nil
}

func (c *SeqCoordinator) retryAfterRedisError() time.Duration {
	c.redisErrors++
	retryIn := c.config.RetryInterval * time.Duration(c.redisErrors)
	if retryIn > c.config.UpdateInterval {
		retryIn = c.config.UpdateInterval
	}
	return retryIn
}

func (c *SeqCoordinator) noRedisError() time.Duration {
	c.redisErrors = 0
	return c.config.UpdateInterval
}

// update for the prev known-chosen sequencer (no need to load new messages)
func (c *SeqCoordinator) updateWithLockout(ctx context.Context, nextChosen string) time.Duration {
	if nextChosen != "" && nextChosen != c.config.Url() {
		// was the active sequencer, but no longer
		// we maintain chosen status if we had it and nobody in the priorities wants the lockout
		setPrevChosenTo := nextChosen
		if c.sequencer != nil {
			err := c.sequencer.ForwardTo(nextChosen)
			if err != nil {
				// The error was already logged in ForwardTo, just clean up state.
				// Setting prevChosenSequencer to an empty string will cause the next update to attempt to reconnect.
				setPrevChosenTo = ""
			}
		}
		if err := c.chosenOneRelease(ctx); err != nil {
			log.Warn("coordinator failed chosen one release", "err", err)
			return c.retryAfterRedisError()
		}
		c.prevChosenSequencer = setPrevChosenTo
		log.Info("released chosen-coordinator lock", "myUrl", c.config.Url(), "nextChosen", nextChosen)
		return c.noRedisError()
	}
	// Was, and still is, the active sequencer
	if c.config.DeleteFinalizedMsgs {
		// Before proceeding, first try deleting finalized messages from redis and setting the finalizedMsgCount key
		if c.sync.syncProgressFetcher != nil {
			finalized, err := c.sync.GetFinalizedMsgCount(ctx)
			if err != nil {
				log.Warn("Error getting finalizedMessageCount from syncMonitor", "err", err)
			} else if finalized == 0 {
				log.Warn("SyncMonitor returned zero finalizedMessageCount")
			} else if err := c.deleteFinalizedMsgsFromRedis(ctx, finalized); err != nil {
				log.Warn("Coordinator failed to delete finalized messages from redis", "err", err)
			}
		}
	}
	// We leave a margin of error of either a five times the update interval or a fifth of the lockout duration, whichever is greater.
	marginOfError := arbmath.MaxInt(c.config.LockoutDuration/5, c.config.UpdateInterval*5)
	if time.Now().Add(marginOfError).Before(atomicTimeRead(&c.lockoutUntil)) {
		// if we recently sequenced - no need for an update
		return c.noRedisError()
	}
	localMsgCount, err := c.streamer.GetMessageCount()
	if err != nil {
		log.Error("coordinator cannot read message count", "err", err)
		return c.config.UpdateInterval
	}
	err = c.acquireLockoutAndWriteMessage(ctx, localMsgCount, localMsgCount, nil, nil)
	if err != nil {
		log.Warn("coordinator failed chosen-one keepalive", "err", err)
		return c.retryAfterRedisError()
	}
	return c.noRedisError()
}

func (c *SeqCoordinator) deleteFinalizedMsgsFromRedis(ctx context.Context, finalized arbutil.MessageIndex) error {
	deleteMsgsAndUpdateFinalizedMsgCount := func(keys []string) error {
		if len(keys) > 0 {
			// To support cases during init we delete keys from reverse (i.e lowest seq num first), so that even if deletion fails in one of the iterations
			// next time deleteFinalizedMsgsFromRedis is called we dont miss undeleted messages, as exists is checked from higher seqnum to lower.
			// In non-init cases it doesn't matter how we delete as we always try to delete from prevFinalized to finalized
			batchDeleteCount := 1000
			for i := len(keys); i > 0; i -= batchDeleteCount {
				if err := c.RedisCoordinator().Client.Del(ctx, keys[max(0, i-batchDeleteCount):i]...).Err(); err != nil {
					return fmt.Errorf("error deleting finalized messages and their signatures from redis: %w", err)
				}
			}
		}
		finalizedBytes, err := c.msgCountToSignedBytes(finalized)
		if err != nil {
			return err
		}
		if err = c.RedisCoordinator().Client.Set(ctx, redisutil.FINALIZED_MSG_COUNT_KEY, finalizedBytes, c.config.SeqNumDuration).Err(); err != nil {
			return fmt.Errorf("couldn't set %s key to current finalizedMsgCount in redis: %w", redisutil.FINALIZED_MSG_COUNT_KEY, err)
		}
		return nil
	}
	prevFinalized, err := c.getRemoteFinalizedMsgCount(ctx)
	if errors.Is(err, redis.Nil) {
		var keys []string
		for msg := finalized - 1; msg > 0; msg-- {
			exists, err := c.RedisCoordinator().Client.Exists(ctx, redisutil.MessageKeyFor(msg), redisutil.MessageSigKeyFor(msg)).Result()
			if err != nil {
				// If there is an error deleting finalized messages during init, we retry later either from this sequencer or from another
				return err
			}
			if exists == 0 {
				break
			}
			keys = append(keys, redisutil.MessageKeyFor(msg), redisutil.MessageSigKeyFor(msg))
		}
		log.Info("Initializing finalizedMsgCount and deleting finalized messages from redis", "finalizedMsgCount", finalized)
		return deleteMsgsAndUpdateFinalizedMsgCount(keys)
	} else if err != nil {
		return fmt.Errorf("error getting finalizedMsgCount value from redis: %w", err)
	}
	remoteMsgCount, err := c.getRemoteMsgCountImpl(ctx, c.RedisCoordinator().Client)
	if err != nil {
		return fmt.Errorf("cannot get remote message count: %w", err)
	}
	msgToDelete := min(finalized, remoteMsgCount)
	if prevFinalized < msgToDelete {
		keys := make([]string, 0, (msgToDelete-prevFinalized)*2) // *2 = one message key + one signature key per message
		for msg := prevFinalized; msg < msgToDelete; msg++ {
			keys = append(keys, redisutil.MessageKeyFor(msg), redisutil.MessageSigKeyFor(msg))
		}
		return deleteMsgsAndUpdateFinalizedMsgCount(keys)
	}
	return nil
}

func (c *SeqCoordinator) blockMetadataAt(ctx context.Context, pos arbutil.MessageIndex) (common.BlockMetadata, error) {
	blockMetadataStr, err := c.RedisCoordinator().GetIfInQuorum(ctx, redisutil.BlockMetadataKeyFor(pos))
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	return common.BlockMetadata(blockMetadataStr), nil
}

// updatePriorityMetric reports this sequencer's zero-based rank in the given
// coordinator priorities list, or -1 if it isn't listed — including when the
// list is unset or couldn't be read this tick (pass nil in that case).
func (c *SeqCoordinator) updatePriorityMetric(priorities []string) {
	sequencerPriority.Update(int64(slices.Index(priorities, c.config.Url())))
}

func (c *SeqCoordinator) update(ctx context.Context) (time.Duration, error) {
	chosenSeq, priorities, err := c.RedisCoordinator().RecommendSequencerWantingLockoutAndPriorities(ctx)
	c.updatePriorityMetric(priorities)
	if err != nil {
		log.Warn("coordinator failed finding sequencer wanting lockout", "err", err)
		return c.retryAfterRedisError(), nil
	}
	if c.prevChosenSequencer == c.config.Url() {
		return c.updateWithLockout(ctx, chosenSeq), nil
	}
	if chosenSeq != c.config.Url() && chosenSeq != c.prevChosenSequencer {
		var err error
		if c.sequencer != nil {
			err = c.sequencer.ForwardTo(chosenSeq)
		}
		if err == nil {
			c.prevChosenSequencer = chosenSeq
			log.Info("chosen sequencer changing", "recommended", chosenSeq)
		} else {
			// The error was already logged in ForwardTo, just clean up state.
			// Next run this will attempt to reconnect.
			c.prevChosenSequencer = ""
		}
	}

	// read messages from redis
	localMsgCount, err := c.streamer.GetMessageCount()
	if err != nil {
		log.Error("cannot read message count", "err", err)
		return c.config.UpdateInterval, nil
	}
	// Cache the previous redis coordinator's message count
	if c.prevRedisCoordinator != nil && c.prevRedisMessageCount == 0 {
		prevRemoteMsgCount, err := c.getRemoteMsgCountImpl(ctx, c.prevRedisCoordinator.Client)
		if err != nil {
			log.Warn("cannot get remote message count", "err", err)
			return c.retryAfterRedisError(), nil
		}
		c.prevRedisMessageCount = prevRemoteMsgCount
	}
	remoteFinalizedMsgCount, err := c.getRemoteFinalizedMsgCount(ctx)
	if err != nil {
		loglevel := log.Error
		if errors.Is(err, redis.Nil) {
			loglevel = log.Debug
		}
		loglevel("Cannot get remote finalized message count, might encounter failed to read message warnings later", "err", err)
	}
	remoteMsgCount, err := c.GetRemoteMsgCount()
	if err != nil {
		log.Warn("cannot get remote message count", "err", err)
		return c.retryAfterRedisError(), nil
	}
	readUntil := min(localMsgCount+c.config.MsgPerPoll, remoteMsgCount)
	redisCoordinator := c.RedisCoordinator()
	// If we have a previous redis coordinator,
	// we can read from it until the local message count catches up to the prev coordinator's message count
	if c.prevRedisMessageCount > localMsgCount {
		readUntil = min(readUntil, c.prevRedisMessageCount)
		redisCoordinator = c.prevRedisCoordinator
	}
	if c.prevRedisMessageCount != 0 && localMsgCount >= c.prevRedisMessageCount {
		log.Info("coordinator caught up to prev redis coordinator", "msgcount", localMsgCount, "prevMsgCount", c.prevRedisMessageCount)
	}
	expectedMsgCount := arbmath.SaturatingUSub(readUntil, localMsgCount)
	messages := make([]arbostypes.MessageWithMetadata, 0, expectedMsgCount)
	blockMetadataArr := make([]common.BlockMetadata, 0, expectedMsgCount)
	msgToRead := localMsgCount
	var msgReadErr error
	for msgToRead < readUntil && localMsgCount >= remoteFinalizedMsgCount {
		var resString string
		resString, msgReadErr = redisCoordinator.GetIfInQuorum(ctx, redisutil.MessageKeyFor(msgToRead))
		if msgReadErr != nil && c.sequencer.Synced(ctx) {
			log.Warn("coordinator failed reading message", "pos", msgToRead, "err", msgReadErr)
			break
		}
		rsBytes := []byte(resString)
		var sigString string
		var sigBytes []byte
		sigSeparateKey := true
		sigString, msgReadErr = redisCoordinator.GetIfInQuorum(ctx, redisutil.MessageSigKeyFor(msgToRead))
		if errors.Is(msgReadErr, redis.Nil) {
			// no separate signature. Try reading old-style sig
			if len(rsBytes) < 32 {
				log.Warn("signature not found for msg", "pos", msgToRead)
				msgReadErr = errors.New("signature not found")
				break
			}
			sigBytes = rsBytes[:32]
			rsBytes = rsBytes[32:]
			sigSeparateKey = false
		} else if msgReadErr != nil {
			log.Warn("coordinator failed reading sig", "pos", msgToRead, "err", msgReadErr)
			break
		} else {
			sigBytes = []byte(sigString)
		}
		msgReadErr = c.signer.VerifySignature(ctx, sigBytes, arbmath.UintToBytes(uint64(msgToRead)), rsBytes)
		if msgReadErr != nil {
			log.Warn("coordinator failed verifying message signature", "pos", msgToRead, "err", msgReadErr, "separate-key", sigSeparateKey)
			break
		}
		var message arbostypes.MessageWithMetadata
		err = json.Unmarshal(rsBytes, &message)
		if err != nil {
			log.Warn("coordinator failed to parse message from redis", "pos", msgToRead, "err", err)
			msgReadErr = fmt.Errorf("failed to parse message: %w", err)
			// redis messages spelled "INVALID" will be parsed as invalid L1 message, but only one at a time
			if len(messages) > 0 || string(rsBytes) != redisutil.INVALID_VAL {
				break
			}
			lastDelayedMsg := uint64(0)
			if msgToRead > 0 {
				prevMsg, err := c.streamer.GetMessage(msgToRead - 1)
				if err != nil {
					log.Error("coordinator failed to get msg", "pos", msgToRead-1)
					break
				}
				lastDelayedMsg = prevMsg.DelayedMessagesRead
			}
			message = arbostypes.MessageWithMetadata{
				Message:             arbostypes.InvalidL1Message,
				DelayedMessagesRead: lastDelayedMsg,
			}
		}
		messages = append(messages, message)
		blockMetadata, err := c.blockMetadataAt(ctx, msgToRead)
		if err != nil {
			log.Warn("SeqCoordinator failed reading blockMetadata from redis", "pos", msgToRead, "err", err)
			msgReadErr = err
			break
		}
		blockMetadataArr = append(blockMetadataArr, blockMetadata)
		msgToRead++
	}
	if len(messages) > 0 {
		if err := c.streamer.AddMessages(ctx, localMsgCount, false, messages, blockMetadataArr); err != nil {
			if errors.Is(err, broadcastclient.TransactionStreamerBlockCreationStopped) {
				return time.Duration(0), broadcastclient.TransactionStreamerBlockCreationStopped
			}
			log.Warn("coordinator failed to add messages", "err", err, "pos", localMsgCount, "length", len(messages))
		} else {
			localMsgCount = msgToRead
		}
	}

	if c.config.Url() == redisutil.INVALID_URL {
		return c.noRedisError(), nil
	}

	// Sequencer should want lockout if and only if- its synced, not avoiding lockout and execution processed every message that consensus had 1 second ago
	synced := c.sequencer.Synced(ctx)
	if !synced {
		syncProgress := c.sequencer.FullSyncProgressMap(ctx)
		var detailsList []interface{}
		for key, value := range syncProgress {
			detailsList = append(detailsList, key, value)
		}
		log.Warn("sequencer is not synced", detailsList...)
	}

	wantsLockout := synced && !c.AvoidingLockout()

	// can take over as main sequencer?
	if wantsLockout && localMsgCount >= remoteMsgCount && chosenSeq == c.config.Url() {
		if c.sequencer == nil {
			log.Error("myurl main sequencer, but no sequencer exists")
			return c.noRedisError(), nil
		}
		processedMessages, err := c.streamer.GetProcessedMessageCount(ctx)
		if err != nil {
			log.Warn("coordinator: failed to read processed message count", "err", err)
			processedMessages = 0
		}
		if processedMessages >= localMsgCount {
			// we're here because we don't currently hold the lock
			// sequencer is already either paused or forwarding
			c.sequencer.Pause()
			err := c.acquireLockoutAndWriteMessage(ctx, localMsgCount, localMsgCount, nil, nil)
			if err != nil {
				// this could be just new messages we didn't get yet - even then, we should retry soon
				log.Info("sequencer failed to become chosen", "err", err, "msgcount", localMsgCount)
				// make sure we're marked as wanting the lockout
				if err := c.wantsLockoutUpdate(ctx, c.RedisCoordinator().Client); err != nil {
					log.Warn("failed to update wants lockout key", "err", err)
				}
				c.prevChosenSequencer = ""
				return c.retryAfterRedisError(), nil
			}
			log.Info("caught chosen-coordinator lock", "myUrl", c.config.Url())
			if c.delayedSequencer != nil {
				err = c.delayedSequencer.ForceEnqueue(ctx)
				if err != nil {
					log.Warn("failed enqueueing delayed messages after catching lock", "err", err)
				}
			}
			// This should be redundant now that even non-primary sequencers broadcast over the feed,
			// but the backlog efficiently deduplicates messages, so better safe than sorry.
			err = c.streamer.PopulateFeedBacklog()
			if err != nil {
				log.Warn("failed to populate the feed backlog on lockout acquisition", "err", err)
			}
			c.sequencer.Activate()
			c.prevChosenSequencer = c.config.Url()
			return c.noRedisError(), nil
		}
	}

	// update wanting the lockout
	var wantsLockoutErr error
	if wantsLockout {
		//nolint:nilerr	// we want to retry after redis error
		wantsLockoutErr = c.wantsLockoutUpdate(ctx, c.RedisCoordinator().Client)
	} else {
		//nolint:nilerr	// we want to retry after redis error
		wantsLockoutErr = c.wantsLockoutRelease(ctx)
	}
	if wantsLockoutErr != nil {
		log.Warn("coordinator failed to update its wanting lockout status", "err", wantsLockoutErr)
	}

	if (wantsLockoutErr != nil) || (msgReadErr != nil) {
		//nolint:nilerr	// we want to retry after redis error
		return c.retryAfterRedisError(), nil
	}
	return c.noRedisError(), nil
}

// Warning: acquires the wantsLockoutMutex
func (c *SeqCoordinator) AvoidingLockout() bool {
	c.wantsLockoutMutex.Lock()
	defer c.wantsLockoutMutex.Unlock()
	return c.avoidLockout > 0
}

// Warning: acquires the wantsLockoutMutex
func (c *SeqCoordinator) DebugPrint() string {
	c.wantsLockoutMutex.Lock()
	defer c.wantsLockoutMutex.Unlock()
	return fmt.Sprint("Url:", c.config.Url(),
		" prevChosenSequencer:", c.prevChosenSequencer,
		" reportedWantsLockout:", c.reportedWantsLockout,
		" lockoutUntil:", c.lockoutUntil.Load(),
		" redisErrors:", c.redisErrors)
}

type seqCoordinatorChosenHealthcheck struct {
	c *SeqCoordinator
}

func (h seqCoordinatorChosenHealthcheck) ServeHTTP(response http.ResponseWriter, _ *http.Request) {
	if h.c.CurrentlyChosen() {
		response.WriteHeader(http.StatusOK)
	} else {
		response.WriteHeader(http.StatusServiceUnavailable)
	}
}

func (c *SeqCoordinator) launchHealthcheckServer(ctx context.Context) {
	server := &http.Server{
		Addr:              c.config.ChosenHealthcheckAddr,
		Handler:           seqCoordinatorChosenHealthcheck{c},
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		err := server.Shutdown(ctx)
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			log.Warn("error shutting down coordinator chosen healthcheck server", "err", err)
		}
	}()

	err := server.ListenAndServe()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Warn("error serving coordinator chosen healthcheck server", "err", err)
	}
}

func (c *SeqCoordinator) Start(ctxIn context.Context) {
	c.StopWaiter.Start(ctxIn, c)
	chooseRedisAndUpdateChan := make(chan struct{}, 1)
	err := stopwaiter.CallIterativelyWith[struct{}](
		&c.StopWaiterSafe,
		func(ctx context.Context, ignored struct{}) time.Duration {
			interval, err := c.chooseRedisAndUpdate(ctx)
			if errors.Is(err, broadcastclient.TransactionStreamerBlockCreationStopped) {
				log.Info("stopping block creation in sequencer because transaction streamer has stopped")
				close(chooseRedisAndUpdateChan)
			}
			return interval
		},
		chooseRedisAndUpdateChan,
	)
	if err != nil {
		log.Warn("error in starting iterative call to chooseRedisAndUpdate", "err", err)
	}
	if c.config.ChosenHealthcheckAddr != "" {
		c.StopWaiter.LaunchThread(c.launchHealthcheckServer)
	}
	// Verifies that c.config.MyUrl is valid and is in the priorities list in redis
	if c.config.Url() == redisutil.INVALID_URL {
		return // skip if used for read access only
	}
	priorities, err := c.RedisCoordinator().GetPriorities(ctxIn)
	if err != nil {
		log.Error("Error fetching priorities list from redis during start up", "err", err)
		return
	}
	for _, addr := range priorities {
		if addr == c.config.MyUrl {
			// Validate c.config.MyUrl by connecting to self
			parsedURL, err := url.Parse(addr)
			if err != nil {
				log.Error("Failed to parse --node.seq-coordinator.my-url", "myUrl", addr, "err", err)
				return
			}
			conn, err := net.DialTimeout("tcp", parsedURL.Host, 5*time.Second)
			if err != nil {
				log.Error("Failed to connect to sequencer's url specified in --node.seq-coordinator.my-url", "myUrl", addr, "err", err)
			} else {
				conn.Close()
			}
			return
		}
	}
	log.Error("Sequencer did not find its URL in the priorities list in redis", "myUrl", c.config.MyUrl)
}

func (c *SeqCoordinator) chooseRedisAndUpdate(ctx context.Context) (time.Duration, error) {
	// If we have a new redis coordinator, and we haven't switched to it yet, try to switch.
	if c.newRedisCoordinator != nil && c.prevRedisCoordinator == nil {
		// If we fail to try to switch, we'll retry soon.
		if err := c.trySwitchingRedis(ctx); err != nil {
			log.Warn("error while trying to switch redis coordinator", "err", err)
			return c.retryAfterRedisError(), nil
		}
	}
	return c.update(ctx)
}

func (c *SeqCoordinator) trySwitchingRedis(ctx context.Context) error {
	err := c.wantsLockoutUpdate(ctx, c.newRedisCoordinator.Client)
	if err != nil {
		return err
	}
	current, err := c.CurrentChosenSequencer(ctx)
	if err != nil {
		log.Warn("failed to get current chosen sequencer", "err", err)
		return err
	}
	// If the chosen key is set to switch, we need to switch to the new redis coordinator.
	if current == redisutil.SWITCHED_REDIS {
		err = c.wantsLockoutUpdate(ctx, c.RedisCoordinator().Client)
		if err != nil {
			return err
		}
		c.setRedisCoordinator(c.newRedisCoordinator)
	}
	return nil
}

// Calls check() every c.config.RetryInterval until it returns true, or the context times out.
func (c *SeqCoordinator) waitFor(ctx context.Context, check func() bool) bool {
	for {
		result := check()
		if result {
			return true
		}
		select {
		case <-ctx.Done():
			// The caller should've already logged an info line with context about what it's waiting on
			return false
		case <-time.After(c.config.RetryInterval):
		}
	}
}

func (c *SeqCoordinator) PrepareForShutdown() {
	ctx := c.StopWaiter.GetContext()
	// Any errors/failures here are logged in these methods
	c.AvoidLockout(ctx)
	c.TryToHandoffChosenOne(ctx)
}

func (c *SeqCoordinator) StopAndWait() {
	c.StopWaiter.StopAndWait()
	// We've just stopped our normal context so we need to use our parent's context.
	parentCtx := c.StopWaiter.GetParentContext()
	for i := 0; i <= c.config.ReleaseRetries || c.config.ReleaseRetries < 0; i++ {
		log.Info("releasing wants lockout key", "myUrl", c.config.Url(), "attempt", i)
		err := c.wantsLockoutRelease(parentCtx)
		if err == nil {
			c.noRedisError()
			break
		} else {
			log.Error("failed to release wanting the lockout on shutdown", "err", err)
			time.Sleep(c.retryAfterRedisError())
		}
	}
	for i := 0; i < c.config.ReleaseRetries || c.config.ReleaseRetries < 0; i++ {
		log.Info("releasing chosen one", "myUrl", c.config.Url(), "attempt", i)
		err := c.chosenOneRelease(parentCtx)
		if err == nil {
			c.noRedisError()
			break
		} else {
			log.Error("failed to release chosen one status on shutdown", "err", err)
			time.Sleep(c.retryAfterRedisError())
		}
	}
	_ = c.RedisCoordinator().Client.Close()
}

func (c *SeqCoordinator) CurrentlyChosen() bool {
	return time.Now().Before(atomicTimeRead(&c.lockoutUntil))
}

// SequencingMessage persists blockMetadata and message from the active sequencer to redis, this is used by other sequencers to stay up-to-date
func (c *SeqCoordinator) SequencingMessage(pos arbutil.MessageIndex, msg *arbostypes.MessageWithMetadata, blockMetadata common.BlockMetadata) error {
	if !c.CurrentlyChosen() {
		return fmt.Errorf("%w: not main sequencer", execution.ErrRetrySequencer)
	}
	if err := c.acquireLockoutAndWriteMessage(c.GetContext(), pos, pos+1, msg, blockMetadata); err != nil {
		return err
	}
	return nil
}

// Returns true if the wanting the lockout key was released.
// The seq coordinator is internally marked as disliking the lockout regardless, so you might want to call SeekLockout on error.
func (c *SeqCoordinator) AvoidLockout(ctx context.Context) bool {
	c.wantsLockoutMutex.Lock()
	c.avoidLockout++
	c.wantsLockoutMutex.Unlock()
	log.Info("avoiding lockout", "myUrl", c.config.Url())
	err := c.wantsLockoutRelease(ctx)
	if err != nil {
		log.Error("failed to release wanting the lockout in redis", "err", err)
		return false
	}
	return true
}

// Returns true on success.
func (c *SeqCoordinator) TryToHandoffChosenOne(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, c.config.HandoffTimeout)
	defer cancel()
	if c.CurrentlyChosen() {
		log.Info("waiting for another sequencer to become chosen...", "timeout", c.config.HandoffTimeout, "myUrl", c.config.Url())
		success := c.waitFor(ctx, func() bool {
			current, err := c.CurrentChosenSequencer(ctx)
			if err != nil {
				return false
			}
			if current == "" {
				return false
			}
			if current == c.config.Url() {
				return false
			}
			return true
		})
		if success {
			wantsLockout, err := c.RedisCoordinator().RecommendSequencerWantingLockout(ctx)
			if err == nil {
				log.Info("released chosen one status; a new sequencer hopefully wants to acquire it", "delay", c.config.SafeShutdownDelay, "wantsLockout", wantsLockout)
			} else {
				log.Warn("succeeded in releasing chosen one status but failed to get sequencer wanting lockout", "err", err)
			}
		} else {
			log.Error("timed out waiting for another sequencer to become chosen", "timeout", c.config.HandoffTimeout)
		}
		return success
	}
	return true
}

// Undoes the effects of AvoidLockout. AvoidLockout must've been called before an equal number of times.
func (c *SeqCoordinator) SeekLockout(ctx context.Context) {
	c.wantsLockoutMutex.Lock()
	defer c.wantsLockoutMutex.Unlock()
	c.avoidLockout--
	log.Info("seeking lockout", "myUrl", c.config.Url())
	if c.sequencer.Synced(ctx) {
		// Even if this errors we still internally marked ourselves as wanting the lockout
		err := c.wantsLockoutUpdateWithMutex(ctx, c.RedisCoordinator().Client)
		if err != nil {
			log.Warn("failed to set wants lockout key in redis after seeking lockout again", "err", err)
		}
	}
}
