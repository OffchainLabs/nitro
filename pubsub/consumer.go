// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package pubsub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/spf13/pflag"

	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/util/stopwaiter"
)

// lint:require-exhaustive-initialization
type ConsumerConfig struct {
	// Timeout of result entry in Redis.
	ResponseEntryTimeout time.Duration `koanf:"response-entry-timeout"`
	// Minimum idle time after which messages will be autoclaimed
	IdletimeToAutoclaim time.Duration `koanf:"idletime-to-autoclaim"`
	// Enables retrying too long pending messages
	Retry bool `koanf:"retry"`
	// Number of message retries after which we set error response
	MaxRetryCount int64 `koanf:"max-retry-count"`
}

var DefaultConsumerConfig = ConsumerConfig{
	ResponseEntryTimeout: time.Hour,
	IdletimeToAutoclaim:  5 * time.Minute,
	Retry:                true,
	MaxRetryCount:        -1,
}

// TestConsumerConfig autoclaims after 30 ms, so on a loaded machine a live
// message is routinely stolen and completed twice; see Consume's at-least-once
// contract below. A test running more than one consumer on a stream has to
// tolerate duplicates (compare sets, or dedupe as the auctioneer's
// unackedBids does), or set a longer threshold if it does not exercise
// autoclaim.
var TestConsumerConfig = ConsumerConfig{
	ResponseEntryTimeout: time.Minute,
	IdletimeToAutoclaim:  30 * time.Millisecond,
	Retry:                true,
	MaxRetryCount:        -1,
}

var ErrAlreadySet = errors.New("redis key already set")

func ConsumerConfigAddOptions(prefix string, f *pflag.FlagSet) {
	ConsumerConfigAddOptionsWithDefaults(prefix, f, DefaultConsumerConfig)
}

func ConsumerConfigAddOptionsWithDefaults(prefix string, f *pflag.FlagSet, defaultConfig ConsumerConfig) {
	f.Duration(prefix+".response-entry-timeout", defaultConfig.ResponseEntryTimeout, "timeout for response entry")
	f.Duration(prefix+".idletime-to-autoclaim", defaultConfig.IdletimeToAutoclaim, "After a message spends this amount of time in PEL (Pending Entries List i.e claimed by another consumer but not Acknowledged) it will be allowed to be autoclaimed by other consumers. This option should be set to the same value for all consumers and producers.")
	f.Bool(prefix+".retry", defaultConfig.Retry, "enables autoclaim for this consumer, if set to false this consumer will not check messages from PEL (Pending Entries List)")
	f.Int64(prefix+".max-retry-count", defaultConfig.MaxRetryCount, "number of message retries after which this consumer will set an error response and Acknowledge the message (-1 = no limit)")
}

// Consumer implements a consumer for redis stream provides heartbeat to
// indicate it is alive.
type Consumer[Request any, Response any] struct {
	stopwaiter.StopWaiter
	id          string
	client      redis.UniversalClient
	redisStream string
	redisGroup  string
	cfg         *ConsumerConfig

	// Idle messages will be reclaimed randomly from the oldest idle N messages.
	// Note: Not exposed as a configuration option because it affects semantic
	// correctness for for some use cases.
	claimAmongOldestIdleN int64
}

type Message[Request any] struct {
	ID    string
	Value Request
	Ack   func()
}

func NewConsumer[Request any, Response any](client redis.UniversalClient, streamName string, cfg *ConsumerConfig) (*Consumer[Request, Response], error) {
	if streamName == "" {
		return nil, fmt.Errorf("redis stream name cannot be empty")
	}
	return &Consumer[Request, Response]{
		id:          uuid.NewString(),
		client:      client,
		redisStream: streamName,
		redisGroup:  streamName, // There is 1-1 mapping of redis stream and consumer group.
		cfg:         cfg,

		claimAmongOldestIdleN: 50, // Default for most use cases.
	}, nil
}

// Set the Consumer to reprocess idle messages in a deterministic order.
func (c *Consumer[Request, Response]) EnableDeterministicReprocessing() {
	c.claimAmongOldestIdleN = 1
}

// Start starts the consumer to iteratively perform heartbeat in configured intervals.
func (c *Consumer[Request, Response]) Start(ctx context.Context) {
	c.StopWaiter.Start(ctx, c)
}

func (c *Consumer[Request, Response]) Id() string {
	return c.id
}

func (c *Consumer[Request, Response]) StopAndWait() {
	c.StopWaiter.StopAndWait()
}

func (c *Consumer[Request, Response]) RedisClient() redis.UniversalClient {
	return c.client
}

func (c *Consumer[Request, Response]) StreamName() string {
	return c.redisStream
}

func decrementMsgIdByOne(msgId string) string {
	id, err := getUintParts(msgId)
	if err != nil {
		log.Error("Error decrementing start of XAutoClaim by one, defaulting to 0", "err", err)
		return "0"
	}
	if id[1] > 0 {
		return strconv.FormatUint(id[0], 10) + "-" + strconv.FormatUint(id[1]-1, 10)
	} else if id[0] > 0 {
		return strconv.FormatUint(id[0]-1, 10) + "-" + strconv.FormatUint(math.MaxUint64, 10)
	}
	return "0"
}

// Consume first checks if there exists a pending message claimed by an
// unresponsive consumer, if not then reads from the stream.
//
// Delivery is at-least-once, not exactly-once: a message whose claimant goes
// idle past IdletimeToAutoclaim before acking can be autoclaimed and
// processed again by another Retry-enabled consumer.
func (c *Consumer[Request, Response]) Consume(ctx context.Context) (*Message[Request], error) {
	var messages []redis.XMessage
	if c.cfg.Retry {
		// First try to XAUTOCLAIM, with start as a random messageID from PEL with MinIdle as IdletimeToAutoclaim
		// this prioritizes processing PEL messages that have been waiting for more than IdletimeToAutoclaim duration
		if pendingMsgs, err := c.client.XPendingExt(ctx, &redis.XPendingExtArgs{
			Stream: c.redisStream,
			Group:  c.redisGroup,
			Start:  "-",
			End:    "+",
			Count:  c.claimAmongOldestIdleN,
			Idle:   c.cfg.IdletimeToAutoclaim,
		}).Result(); err != nil {
			if !errors.Is(err, redis.Nil) {
				log.Error("Error from XpendingExt in getting PEL for auto claim", "err", err, "pendingLen", len(pendingMsgs))
			}
		} else if len(pendingMsgs) > 0 {
			if c.cfg.MaxRetryCount != -1 {
				// choose messages that didn't exceed MaxRetryCount
				var exceededRetries []redis.XPendingExt
				var filtered []redis.XPendingExt
				for _, msg := range pendingMsgs {
					if msg.RetryCount > c.cfg.MaxRetryCount {
						exceededRetries = append(exceededRetries, msg)
					} else {
						filtered = append(filtered, msg)
					}
				}
				if len(exceededRetries) > 0 {
					// set error for one randomly chosen pending message
					// * error set for only one message - avoid starving message processing
					// * randomly chosen - mitigation for multiple consumers trying to set error for the same msg
					idx := rand.Intn(len(exceededRetries))
					if err := c.SetError(ctx, exceededRetries[idx].ID, "too many retries"); err != nil {
						logger := log.Error
						if errors.Is(err, ErrAlreadySet) {
							// if error is already set, that's not a real error
							logger = log.Debug
						}
						logger("Failed to set error response for a message that exceeded retries limit", "err", err, "retryCount", exceededRetries[idx].RetryCount)
					}
				}
				pendingMsgs = filtered
			}
			if len(pendingMsgs) > 0 {
				// attempt auto-claiming one randomly chosen message;
				// random choice is a mitigation for multiple consumers trying to claim same msg
				idx := rand.Intn(len(pendingMsgs))
				messages, _, err = c.client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
					Group:    c.redisGroup,
					Consumer: c.id,
					MinIdle:  c.cfg.IdletimeToAutoclaim, // Minimum idle time for messages to claim (in milliseconds)
					Stream:   c.redisStream,
					Start:    decrementMsgIdByOne(pendingMsgs[idx].ID),
					Count:    1,
				}).Result()
				if err != nil {
					log.Info("error from xautoclaim", "err", err)
				}
			}
		}
	}
	if len(messages) == 0 {
		// If we fail to autoclaim then we do not retry but instead fallback to reading new messages
		res, err := c.client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    c.redisGroup,
			Consumer: c.id,
			// Receive only messages that were never delivered to any other consumer,
			// that is, only new messages.
			Streams: []string{c.redisStream, ">"},
			Count:   1,
			Block:   time.Millisecond, // 0 seems to block the read instead of immediately returning
		}).Result()
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading message for consumer: %q: %w", c.id, err)
		}
		if len(res) != 1 || len(res[0].Messages) != 1 {
			return nil, fmt.Errorf("redis returned entries: %+v, for querying single message", res)
		}
		messages = res[0].Messages
	}

	var (
		value    = messages[0].Values[messageKey]
		data, ok = (value).(string)
	)
	if !ok {
		return nil, errors.New("error casting request to string")
	}
	var req Request
	if err := json.Unmarshal([]byte(data), &req); err != nil {
		return nil, fmt.Errorf("unmarshaling value: %v, error: %w", value, err)
	}
	ackNotifier := make(chan struct{})
	c.StopWaiter.LaunchThread(func(ctx context.Context) {
		for {
			// Use XClaimJustID so that we would have clear difference between invalid requests that are claimed multiple times due to xautoclaim and
			// valid requests that are just being claimed in regular intervals to indicate heartbeat
			if ids, err := c.client.XClaimJustID(ctx, &redis.XClaimArgs{
				Stream:   c.redisStream,
				Group:    c.redisGroup,
				Consumer: c.id,
				MinIdle:  0,
				Messages: []string{messages[0].ID},
			}).Result(); err != nil {
				log.Error("Error claiming message, it might be possible that other consumers might pick this request", "msgID", messages[0].ID)
			} else if len(ids) == 0 {
				log.Warn("XClaimJustID returned empty response when indicating heartbeat", "msgID", messages[0].ID)
			} else if len(ids) > 1 {
				log.Error("XClaimJustID returned response with more than entry", "msgIDs", ids)
			}
			select {
			case <-ackNotifier:
				return
			case <-ctx.Done():
				log.Info("Context done while claiming message to indicate heartbeat", "messageID", messages[0].ID, "error", ctx.Err().Error())
				if c.StopWaiter.GetParentContext().Err() == nil {
					// Proceeding to set the Idle time of message to IdletimeToAutoclaim to allow it to be picked by other consumers
					if err := c.client.Do(c.StopWaiter.GetParentContext(), "XCLAIM", c.redisStream, c.redisGroup, c.id, 0, messages[0].ID, "IDLE", c.cfg.IdletimeToAutoclaim.Milliseconds()).Err(); err != nil {
						log.Error("error when trying to set the idle time of currently worked on message to IdletimeToAutoclaim", "messageID", messages[0].ID, "err", err)
					}
				}
				return
			case <-time.After(c.cfg.IdletimeToAutoclaim / 2):
			}
		}
	})
	log.Debug("Redis stream consuming", "consumer_id", c.id, "message_id", messages[0].ID)
	return &Message[Request]{
		ID:    messages[0].ID,
		Value: req,
		Ack:   func() { close(ackNotifier) },
	}, nil
}

func (c *Consumer[Request, Response]) SetResult(ctx context.Context, messageID string, result Response) error {
	resp, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("marshaling result: %w", err)
	}
	resultKey := ResultKeyFor(c.StreamName(), messageID)
	log.Debug("consumer: setting result", "cid", c.id, "msgIdInStream", messageID, "resultKeyInRedis", resultKey)
	acquired, err := c.client.SetNX(ctx, resultKey, resp, c.cfg.ResponseEntryTimeout).Result()
	if !acquired && err == nil {
		err = ErrAlreadySet
	}
	if err != nil {
		return fmt.Errorf("setting result for message with message-id in stream: %v, error: %w", messageID, err)
	}
	log.Debug("consumer: xack", "cid", c.id, "messageId", messageID)
	if _, err := c.client.XAck(ctx, c.redisStream, c.redisGroup, messageID).Result(); err != nil {
		return fmt.Errorf("acking message: %v, error: %w", messageID, err)
	}
	log.Debug("consumer: xdel", "cid", c.id, "messageId", messageID)
	if _, err := c.client.XDel(ctx, c.redisStream, messageID).Result(); err != nil {
		return fmt.Errorf("deleting message: %v, error: %w", messageID, err)
	}
	return nil
}

func (c *Consumer[Request, Response]) SetError(ctx context.Context, messageID string, error string) error {
	errorKey := ErrorKeyFor(c.StreamName(), messageID)
	log.Debug("consumer: setting error", "cid", c.id, "msgIdInStream", messageID, "errorKeyInRedis", errorKey)
	acquired, err := c.client.SetNX(ctx, errorKey, error, c.cfg.ResponseEntryTimeout).Result()
	if !acquired && err == nil {
		err = ErrAlreadySet
	}
	if err != nil {
		return fmt.Errorf("setting error for message with message-id in stream: %v, error: %w", messageID, err)
	}
	log.Debug("consumer: xack", "cid", c.id, "messageId", messageID)
	if _, err := c.client.XAck(ctx, c.redisStream, c.redisGroup, messageID).Result(); err != nil {
		return fmt.Errorf("acking message: %v, error: %w", messageID, err)
	}
	log.Debug("consumer: xdel", "cid", c.id, "messageId", messageID)
	if _, err := c.client.XDel(ctx, c.redisStream, messageID).Result(); err != nil {
		return fmt.Errorf("deleting message: %v, error: %w", messageID, err)
	}
	return nil
}
