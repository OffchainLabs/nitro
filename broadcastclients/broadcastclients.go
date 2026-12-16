// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package broadcastclients

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/broadcastclient"
	"github.com/offchainlabs/nitro/broadcaster/message"
	"github.com/offchainlabs/nitro/util/contracts"
	"github.com/offchainlabs/nitro/util/stopwaiter"
	"github.com/offchainlabs/nitro/util/stopwaiter/stoppable"
)

const FeedGapLogMsg = "gap in sequencer feed, filling it from the REST backlog"

const ROUTER_QUEUE_SIZE = 1024
const RECENT_FEED_INITIAL_MAP_SIZE = 1024
const RECENT_FEED_ITEM_TTL = time.Second * 10
const MAX_FEED_INACTIVE_TIME = time.Second * 5
const PRIMARY_FEED_UPTIME = time.Minute * 10

type Router struct {
	stopwaiter.StopWaiter
	messageChan                 chan message.BroadcastFeedMessage
	confirmedSequenceNumberChan chan arbutil.MessageIndex

	forwardTxStreamer       broadcastclient.TransactionStreamerInterface
	forwardConfirmationChan chan arbutil.MessageIndex
}

func (r *Router) AddBroadcastMessages(feedMessages []*message.BroadcastFeedMessage) error {
	for _, feedMessage := range feedMessages {
		r.messageChan <- *feedMessage
	}
	return nil
}

// feedBackfiller fills gaps between the node's messages and the live feed over the feed's REST
// backlog API. Kept as an interface so tests can stand in for it.
type feedBackfiller interface {
	stoppable.StoppableChild
	Head() (arbutil.MessageIndex, error)
	Trigger()
}

type BroadcastClients struct {
	stopwaiter.StopWaiter
	primaryClients   []*broadcastclient.BroadcastClient
	secondaryClients []*broadcastclient.BroadcastClient
	secondaryURL     []string
	makeClient       func(string, *Router, arbutil.MessageIndex) (*broadcastclient.BroadcastClient, error)

	primaryRouter   *Router
	secondaryRouter *Router

	backfiller feedBackfiller

	// Use atomic access
	connected         atomic.Int32
	latestSequenceNum atomic.Uint64
}

// NewBroadcastClients takes a nil backfillStreamer when this process cannot fill feed gaps from
// the REST backlog, in which case it never advertises the capability to the feed.
func NewBroadcastClients(
	configFetcher broadcastclient.ConfigFetcher,
	l2ChainId uint64,
	currentMessageCount arbutil.MessageIndex,
	txStreamer broadcastclient.TransactionStreamerInterface,
	backfillStreamer broadcastclient.BackfillTransactionStreamerInterface,
	confirmedSequenceNumberListener chan arbutil.MessageIndex,
	fatalErrChan chan error,
	addrVerifier contracts.AddressVerifierInterface,
) (*BroadcastClients, error) {
	config := configFetcher()
	if len(config.URL) == 0 && len(config.SecondaryURL) == 0 {
		return nil, nil
	}
	newStandardRouter := func() *Router {
		return &Router{
			messageChan:                 make(chan message.BroadcastFeedMessage, ROUTER_QUEUE_SIZE),
			confirmedSequenceNumberChan: make(chan arbutil.MessageIndex, ROUTER_QUEUE_SIZE),
			forwardTxStreamer:           txStreamer,
			forwardConfirmationChan:     confirmedSequenceNumberListener,
		}
	}
	clients := BroadcastClients{
		primaryRouter:    newStandardRouter(),
		secondaryRouter:  newStandardRouter(),
		primaryClients:   make([]*broadcastclient.BroadcastClient, 0, len(config.URL)),
		secondaryClients: make([]*broadcastclient.BroadcastClient, 0, len(config.SecondaryURL)),
		secondaryURL:     config.SecondaryURL,
	}
	clients.latestSequenceNum.Store(uint64(currentMessageCount))

	var backfiller *broadcastclient.Backfiller
	if backfillStreamer != nil && config.Rest.Enable {
		var err error
		backfiller, err = broadcastclient.NewBackfiller(configFetcher, l2ChainId, backfillStreamer, addrVerifier, func() arbutil.MessageIndex {
			return arbutil.MessageIndex(clients.latestSequenceNum.Load())
		})
		if err != nil {
			log.Warn("feed backfill disabled", "err", err)
		} else {
			clients.backfiller = backfiller
		}
	}

	clients.makeClient = func(url string, router *Router, seqNum arbutil.MessageIndex) (*broadcastclient.BroadcastClient, error) {
		return broadcastclient.NewBroadcastClient(
			configFetcher,
			url,
			l2ChainId,
			seqNum,
			router,
			router.confirmedSequenceNumberChan,
			fatalErrChan,
			addrVerifier,
			func(delta int32) { clients.adjustCount(delta) },
			backfiller != nil,
		)
	}

	var lastClientErr error
	for _, address := range config.URL {
		client, err := clients.makeClient(address, clients.primaryRouter, currentMessageCount)
		if err != nil {
			lastClientErr = err
			log.Warn("init broadcast client failed", "address", address, "err", err)
			continue
		}
		clients.primaryClients = append(clients.primaryClients, client)
	}
	if len(clients.primaryClients) == 0 {
		log.Error("no connected feed on startup", "err", lastClientErr)
		return nil, nil
	}

	return &clients, nil
}

func (bcs *BroadcastClients) adjustCount(delta int32) {
	connected := bcs.connected.Add(delta)
	if connected <= 0 {
		log.Error("no connected feed")
	}
}

// Clears out a ticker's channel and resets it to the interval
func clearAndResetTicker(timer *time.Ticker, interval time.Duration) {
	timer.Stop()
	// Clear out any previous ticks
	// A ticker's channel is only buffers one tick, so we don't need a loop here
	select {
	case <-timer.C:
	default:
	}
	timer.Reset(interval)
}

func (bcs *BroadcastClients) Start(ctx context.Context) {
	bcs.StopWaiter.Start(ctx, bcs)
	bcs.primaryRouter.StopWaiter.Start(bcs.GetContext(), bcs.primaryRouter)
	bcs.TrackChild(bcs.primaryRouter)
	bcs.secondaryRouter.StopWaiter.Start(bcs.GetContext(), bcs.secondaryRouter)
	bcs.TrackChild(bcs.secondaryRouter)

	if bcs.backfiller != nil {
		bcs.backfiller.Start(bcs.GetContext())
		bcs.TrackChild(bcs.backfiller)
	}

	for _, client := range bcs.primaryClients {
		client.Start(bcs.GetContext())
		bcs.TrackChild(client)
	}

	nextExpectedSeqNum := arbutil.MessageIndex(bcs.latestSequenceNum.Load())
	if bcs.backfiller != nil {
		if head, err := bcs.backfiller.Head(); err != nil {
			log.Warn("could not read the message count to seed feed gap detection", "err", err)
		} else {
			nextExpectedSeqNum = head
		}
	}

	var lastConfirmed arbutil.MessageIndex
	recentFeedItemsNew := make(map[arbutil.MessageIndex]time.Time, RECENT_FEED_INITIAL_MAP_SIZE)
	recentFeedItemsOld := make(map[arbutil.MessageIndex]time.Time, RECENT_FEED_INITIAL_MAP_SIZE)
	bcs.LaunchThread(func(ctx context.Context) {
		recentFeedItemsCleanup := time.NewTicker(RECENT_FEED_ITEM_TTL)
		startSecondaryFeedTimer := time.NewTicker(MAX_FEED_INACTIVE_TIME)
		stopSecondaryFeedTimer := time.NewTicker(PRIMARY_FEED_UPTIME)
		primaryFeedIsDownTimer := time.NewTicker(MAX_FEED_INACTIVE_TIME)
		defer recentFeedItemsCleanup.Stop()
		defer startSecondaryFeedTimer.Stop()
		defer stopSecondaryFeedTimer.Stop()
		defer primaryFeedIsDownTimer.Stop()

		msgHandler := func(msg message.BroadcastFeedMessage, router *Router) error {
			if _, ok := recentFeedItemsNew[msg.SequenceNumber]; ok {
				return nil
			}
			if _, ok := recentFeedItemsOld[msg.SequenceNumber]; ok {
				return nil
			}
			recentFeedItemsNew[msg.SequenceNumber] = time.Now()

			// Update the latest sequence number seen from any feed
			currentLatest := bcs.latestSequenceNum.Load()
			msgSeqNum := uint64(msg.SequenceNumber)
			for msgSeqNum > currentLatest {
				if bcs.latestSequenceNum.CompareAndSwap(currentLatest, msgSeqNum) {
					break
				}
				currentLatest = bcs.latestSequenceNum.Load()
			}

			if bcs.backfiller != nil && msg.SequenceNumber > nextExpectedSeqNum {
				log.Info(FeedGapLogMsg, "expected", nextExpectedSeqNum, "received", msg.SequenceNumber)
				bcs.backfiller.Trigger()
			}
			if msg.SequenceNumber >= nextExpectedSeqNum {
				nextExpectedSeqNum = msg.SequenceNumber + 1
			}

			if err := router.forwardTxStreamer.AddBroadcastMessages([]*message.BroadcastFeedMessage{&msg}); err != nil {
				return err
			}
			return nil
		}
		confSeqHandler := func(cs arbutil.MessageIndex, router *Router) {
			if cs == lastConfirmed {
				return
			}
			lastConfirmed = cs
			if router.forwardConfirmationChan != nil {
				router.forwardConfirmationChan <- cs
			}
		}

		// Multiple select statements to prioritize reading messages from primary feeds' channels and avoid starving of timers
		for {
			select {
			// Cycle buckets to get rid of old entries
			case <-recentFeedItemsCleanup.C:
				recentFeedItemsOld = recentFeedItemsNew
				recentFeedItemsNew = make(map[arbutil.MessageIndex]time.Time, RECENT_FEED_INITIAL_MAP_SIZE)
			// Primary feeds have been up and running for PRIMARY_FEED_UPTIME=10 mins without a failure, stop the recently started secondary feed
			case <-stopSecondaryFeedTimer.C:
				bcs.stopSecondaryFeed()
			default:
			}

			select {
			case <-ctx.Done():
				return
			// Primary feeds
			case msg := <-bcs.primaryRouter.messageChan:
				if err := msgHandler(msg, bcs.primaryRouter); err != nil {
					if errors.Is(err, broadcastclient.TransactionStreamerBlockCreationStopped) {
						log.Info("stopping block creation in broadcast clients because transaction streamer has stopped")
						return
					}
					log.Error("Error routing message from Primary Sequencer Feeds", "err", err)
				}
				clearAndResetTicker(startSecondaryFeedTimer, MAX_FEED_INACTIVE_TIME)
				clearAndResetTicker(primaryFeedIsDownTimer, MAX_FEED_INACTIVE_TIME)
			case cs := <-bcs.primaryRouter.confirmedSequenceNumberChan:
				confSeqHandler(cs, bcs.primaryRouter)
				clearAndResetTicker(startSecondaryFeedTimer, MAX_FEED_INACTIVE_TIME)
				clearAndResetTicker(primaryFeedIsDownTimer, MAX_FEED_INACTIVE_TIME)
			// Failed to get messages from primary feed for ~5 seconds, reset the timer responsible for stopping a secondary
			case <-primaryFeedIsDownTimer.C:
				clearAndResetTicker(stopSecondaryFeedTimer, PRIMARY_FEED_UPTIME)
			default:
				select {
				case <-ctx.Done():
					return
				// Secondary Feeds
				case msg := <-bcs.secondaryRouter.messageChan:
					if err := msgHandler(msg, bcs.secondaryRouter); err != nil {
						log.Error("Error routing message from Secondary Sequencer Feeds", "err", err)
					}
					clearAndResetTicker(startSecondaryFeedTimer, MAX_FEED_INACTIVE_TIME)
				case cs := <-bcs.secondaryRouter.confirmedSequenceNumberChan:
					confSeqHandler(cs, bcs.secondaryRouter)
					clearAndResetTicker(startSecondaryFeedTimer, MAX_FEED_INACTIVE_TIME)
				case msg := <-bcs.primaryRouter.messageChan:
					if err := msgHandler(msg, bcs.primaryRouter); err != nil {
						log.Error("Error routing message from Primary Sequencer Feeds", "err", err)
					}
					clearAndResetTicker(startSecondaryFeedTimer, MAX_FEED_INACTIVE_TIME)
					clearAndResetTicker(primaryFeedIsDownTimer, MAX_FEED_INACTIVE_TIME)
				case cs := <-bcs.primaryRouter.confirmedSequenceNumberChan:
					confSeqHandler(cs, bcs.primaryRouter)
					clearAndResetTicker(startSecondaryFeedTimer, MAX_FEED_INACTIVE_TIME)
					clearAndResetTicker(primaryFeedIsDownTimer, MAX_FEED_INACTIVE_TIME)
				case <-startSecondaryFeedTimer.C:
					bcs.startSecondaryFeed(ctx)
				case <-primaryFeedIsDownTimer.C:
					clearAndResetTicker(stopSecondaryFeedTimer, PRIMARY_FEED_UPTIME)
				}
			}
		}
	})
}

func (bcs *BroadcastClients) startSecondaryFeed(ctx context.Context) {
	pos := len(bcs.secondaryClients)
	if pos < len(bcs.secondaryURL) {
		url := bcs.secondaryURL[pos]

		latestSeqNum := arbutil.MessageIndex(bcs.latestSequenceNum.Load())
		client, err := bcs.makeClient(url, bcs.secondaryRouter, latestSeqNum)
		if err != nil {
			log.Warn("init broadcast secondary client failed, dropping url", "address", url, "err", err)
			bcs.secondaryURL = append(bcs.secondaryURL[:pos], bcs.secondaryURL[pos+1:]...)
			return
		}
		bcs.secondaryClients = append(bcs.secondaryClients, client)
		client.Start(ctx)
		// Secondary clients are not tracked — they are managed
		// manually by startSecondaryFeed/stopSecondaryFeed.
		log.Info("secondary feed started", "url", url, "startingFromSeq", latestSeqNum)
	} else if len(bcs.secondaryURL) > 0 {
		log.Warn("failed to start a new secondary feed all available secondary feeds were started")
	}
}

func (bcs *BroadcastClients) stopSecondaryFeed() {
	pos := len(bcs.secondaryClients)
	if pos > 0 {
		pos -= 1
		bcs.secondaryClients[pos].StopAndWait()
		bcs.secondaryClients = bcs.secondaryClients[:pos]
		log.Info("disconnected secondary feed", "url", bcs.secondaryURL[pos])

		// flush the secondary feeds' message and confirmedSequenceNumber channels
		for {
			select {
			case <-bcs.secondaryRouter.messageChan:
			case <-bcs.secondaryRouter.confirmedSequenceNumberChan:
			default:
				return
			}
		}
	}
}

func (bcs *BroadcastClients) StopAndWait() {
	// Secondary clients are not tracked (they're managed dynamically),
	// so stop them explicitly for clean websocket shutdown.
	for _, client := range bcs.secondaryClients {
		client.StopAndWait()
	}
	bcs.StopWaiter.StopAndWait()
}
