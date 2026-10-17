// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package broadcastclient

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gobwas/httphead"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsflate"
	"github.com/spf13/pflag"

	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/broadcaster/message"
	"github.com/offchainlabs/nitro/util/contracts"
	"github.com/offchainlabs/nitro/util/signature"
	"github.com/offchainlabs/nitro/util/stopwaiter"
	"github.com/offchainlabs/nitro/wsbroadcastserver"
)

var (
	sourcesConnectedGauge    = metrics.NewRegisteredGauge("arb/feed/sources/connected", nil)
	sourcesDisconnectedGauge = metrics.NewRegisteredGauge("arb/feed/sources/disconnected", nil)
)

var TransactionStreamerBlockCreationStopped = errors.New("block creation stopped in transaction streamer")

type FeedConfig struct {
	Output wsbroadcastserver.BroadcasterConfig `koanf:"output" reload:"hot"`
	Input  Config                              `koanf:"input" reload:"hot"`
}

func (fc *FeedConfig) Validate() error {
	if err := fc.Input.Validate(); err != nil {
		return err
	}
	return fc.Output.Validate()
}

func FeedConfigAddOptions(prefix string, f *pflag.FlagSet, feedInputEnable bool, feedOutputEnable bool) {
	if feedInputEnable {
		ConfigAddOptions(prefix+".input", f)
	}
	if feedOutputEnable {
		wsbroadcastserver.BroadcasterConfigAddOptions(prefix+".output", f)
	}
}

var FeedConfigDefault = FeedConfig{
	Output: wsbroadcastserver.DefaultBroadcasterConfig,
	Input:  DefaultConfig,
}

type Config struct {
	ReconnectInitialBackoff time.Duration            `koanf:"reconnect-initial-backoff" reload:"hot"`
	ReconnectMaximumBackoff time.Duration            `koanf:"reconnect-maximum-backoff" reload:"hot"`
	RequireChainId          bool                     `koanf:"require-chain-id" reload:"hot"`
	RequireFeedVersion      bool                     `koanf:"require-feed-version" reload:"hot"`
	Timeout                 time.Duration            `koanf:"timeout" reload:"hot"`
	URL                     []string                 `koanf:"url"`
	SecondaryURL            []string                 `koanf:"secondary-url"`
	Verify                  signature.VerifierConfig `koanf:"verify"`
	EnableCompression       bool                     `koanf:"enable-compression" reload:"hot"`
	Rest                    RestConfig               `koanf:"rest" reload:"hot"`
}

func (c *Config) Enable() bool {
	return len(c.URL) > 0 && c.URL[0] != ""
}

func (c *Config) Validate() error {
	return c.Rest.Validate()
}

type ConfigFetcher func() *Config

func ConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Duration(prefix+".reconnect-initial-backoff", DefaultConfig.ReconnectInitialBackoff, "initial duration to wait before reconnect, randomized down to zero")
	f.Duration(prefix+".reconnect-maximum-backoff", DefaultConfig.ReconnectMaximumBackoff, "maximum duration to wait before reconnect, randomized down to half")
	f.Bool(prefix+".require-chain-id", DefaultConfig.RequireChainId, "require chain id to be present on connect")
	f.Bool(prefix+".require-feed-version", DefaultConfig.RequireFeedVersion, "require feed version to be present on connect")
	f.Duration(prefix+".timeout", DefaultConfig.Timeout, "duration to wait before timing out connection to sequencer feed")
	f.StringSlice(prefix+".url", DefaultConfig.URL, "list of primary URLs of sequencer feed source")
	f.StringSlice(prefix+".secondary-url", DefaultConfig.SecondaryURL, "list of secondary URLs of sequencer feed source. Would be started in the order they appear in the list when primary feeds fails")
	signature.FeedVerifierConfigAddOptions(prefix+".verify", f)
	f.Bool(prefix+".enable-compression", DefaultConfig.EnableCompression, "enable per message deflate compression support")
	RestConfigAddOptions(prefix+".rest", f)
}

var DefaultConfig = Config{
	ReconnectInitialBackoff: time.Second * 1,
	ReconnectMaximumBackoff: time.Second * 64,
	RequireChainId:          false,
	RequireFeedVersion:      false,
	Verify:                  signature.DefaultFeedVerifierConfig,
	URL:                     []string{},
	SecondaryURL:            []string{},
	Timeout:                 20 * time.Second,
	EnableCompression:       true,
	Rest:                    DefaultRestConfig,
}

var DefaultTestConfig = Config{
	ReconnectInitialBackoff: 0,
	ReconnectMaximumBackoff: 0,
	RequireChainId:          false,
	RequireFeedVersion:      false,
	Verify:                  signature.DefaultFeedVerifierConfig,
	URL:                     []string{""},
	SecondaryURL:            []string{},
	Timeout:                 10 * time.Second,
	EnableCompression:       true,
	Rest:                    RestConfig{Timeout: 2 * time.Second},
}

type TransactionStreamerInterface interface {
	AddBroadcastMessages(feedMessages []*message.BroadcastFeedMessage) error
}

type BroadcastClient struct {
	stopwaiter.StopWaiter

	config       ConfigFetcher
	websocketUrl string
	nextSeqNum   arbutil.MessageIndex
	sigVerifier  *signature.Verifier

	chainId uint64

	// Protects conn, shuttingDown and compression
	connMutex   sync.Mutex
	conn        net.Conn
	compression bool

	dialCount atomic.Int64

	shuttingDown                    bool
	confirmedSequenceNumberListener chan arbutil.MessageIndex
	txStreamer                      TransactionStreamerInterface
	fatalErrChan                    chan error
	adjustCount                     func(int32)
	advertiseBackfill               bool
}

var ErrIncorrectFeedServerVersion = errors.New("incorrect feed server version")
var ErrIncorrectChainId = errors.New("incorrect chain id")
var ErrMissingChainId = errors.New("missing chain id")
var ErrMissingFeedServerVersion = errors.New("missing feed server version")

const fallbackReconnectBackoff = 500 * time.Millisecond

const reconnectErrorThreshold = 5 * time.Minute

const minimumHealthyConnection = 10 * time.Second

func isFatalConnectError(err error) bool {
	return errors.Is(err, ErrMissingChainId) ||
		errors.Is(err, ErrIncorrectChainId) ||
		errors.Is(err, ErrMissingFeedServerVersion) ||
		errors.Is(err, ErrIncorrectFeedServerVersion)
}

func isRateLimited(err error) bool {
	var statusErr ws.StatusError
	return errors.As(err, &statusErr) && int(statusErr) == http.StatusTooManyRequests
}

func (bc *BroadcastClient) reportFatalConnectError(ctx context.Context, err error) {
	log.Error("Fatal feed connection error, node will shut down", "url", bc.websocketUrl, "err", err)
	select {
	case bc.fatalErrChan <- fmt.Errorf("failed connecting to server feed due to %w", err):
	case <-ctx.Done():
	}
}

func nextReconnectBackoff(current, initial, maximum time.Duration) time.Duration {
	if initial <= 0 {
		initial = fallbackReconnectBackoff
	}
	if maximum < initial {
		maximum = initial
	}

	next := current * 2
	if next < initial {
		next = initial
	}
	if next > maximum {
		next = maximum
	}
	return next
}

func withJitter(d time.Duration) time.Duration {
	half := d / 2
	if half <= 0 {
		return d
	}
	return d - rand.N(half)
}

type reconnectBackoff struct {
	current      time.Duration
	failingSince time.Time
}

func (b *reconnectBackoff) next(initial, maximum time.Duration) time.Duration {
	if b.failingSince.IsZero() {
		b.failingSince = time.Now()
	}
	first := b.current == 0
	b.current = nextReconnectBackoff(b.current, initial, maximum)
	if first {
		return rand.N(b.current)
	}
	return withJitter(b.current)
}

func (b *reconnectBackoff) jumpToMaximum(initial, maximum time.Duration) {
	b.current = nextReconnectBackoff(maximum, initial, maximum)
}

func (b *reconnectBackoff) failingFor() time.Duration {
	if b.failingSince.IsZero() {
		return 0
	}
	return time.Since(b.failingSince)
}

func (b *reconnectBackoff) failureLogLevel() func(string, ...interface{}) {
	if b.failingFor() >= reconnectErrorThreshold {
		return log.Error
	}
	return log.Warn
}

func (b *reconnectBackoff) wait(ctx context.Context, initial, maximum time.Duration) error {
	delay := b.next(initial, maximum)
	if delay == 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (b *reconnectBackoff) reset() {
	*b = reconnectBackoff{}
}

func NewBroadcastClient(
	config ConfigFetcher,
	websocketUrl string,
	chainId uint64,
	currentMessageCount arbutil.MessageIndex,
	txStreamer TransactionStreamerInterface,
	confirmedSequencerNumberListener chan arbutil.MessageIndex,
	fatalErrChan chan error,
	addrVerifier contracts.AddressVerifierInterface,
	adjustCount func(int32),
	advertiseBackfill bool,
) (*BroadcastClient, error) {
	sigVerifier, err := signature.NewVerifier(&config().Verify, addrVerifier)
	if err != nil {
		return nil, err
	}
	return &BroadcastClient{
		config:                          config,
		websocketUrl:                    websocketUrl,
		chainId:                         chainId,
		nextSeqNum:                      currentMessageCount,
		txStreamer:                      txStreamer,
		confirmedSequenceNumberListener: confirmedSequencerNumberListener,
		fatalErrChan:                    fatalErrChan,
		sigVerifier:                     sigVerifier,
		adjustCount:                     adjustCount,
		advertiseBackfill:               advertiseBackfill,
	}, err
}

func (bc *BroadcastClient) Start(ctxIn context.Context) {
	bc.StopWaiter.Start(ctxIn, bc)
	if bc.StopWaiter.Stopped() {
		log.Info("broadcast client has already been stopped, not starting")
		return
	}
	bc.LaunchThread(func(ctx context.Context) {
		var backoff reconnectBackoff
		earlyFrameData, err := bc.connectWithBackoff(ctx, &backoff)
		if err != nil {
			return
		}
		bc.startBackgroundReader(earlyFrameData, &backoff)
	})
}

func (bc *BroadcastClient) connect(ctx context.Context, nextSeqNum arbutil.MessageIndex) (io.Reader, error) {
	if len(bc.websocketUrl) == 0 {
		// Nothing to do
		return nil, nil
	}

	httpHeader := http.Header{
		wsbroadcastserver.HTTPHeaderFeedClientVersion:       []string{strconv.Itoa(wsbroadcastserver.FeedClientVersion)},
		wsbroadcastserver.HTTPHeaderRequestedSequenceNumber: []string{strconv.FormatUint(uint64(nextSeqNum), 10)},
	}
	if bc.advertiseBackfill {
		httpHeader[wsbroadcastserver.HTTPHeaderFeedBackfill] = []string{feedBackfillHeaderValue}
	}
	header := ws.HandshakeHeaderHTTP(httpHeader)

	log.Info("connecting to arbitrum inbox message broadcaster", "url", bc.websocketUrl)
	var foundChainId bool
	var foundFeedServerVersion bool
	var chainId uint64
	var feedServerVersion uint64

	config := bc.config()
	var extensions []httphead.Option
	deflateExt := wsflate.DefaultParameters.Option()
	if config.EnableCompression {
		extensions = []httphead.Option{deflateExt}
	}
	timeoutDialer := ws.Dialer{
		Header: header,
		OnHeader: func(key, value []byte) (err error) {
			headerName := string(key)
			headerValue := string(value)
			if headerName == wsbroadcastserver.HTTPHeaderFeedServerVersion {
				foundFeedServerVersion = true
				feedServerVersion, err = strconv.ParseUint(headerValue, 0, 64)
				if err != nil {
					return err
				}
				if feedServerVersion != wsbroadcastserver.FeedServerVersion {
					log.Error(
						"incorrect feed server version",
						"expectedFeedServerVersion",
						wsbroadcastserver.FeedServerVersion,
						"actualFeedServerVersion",
						feedServerVersion,
					)
					return ErrIncorrectFeedServerVersion
				}
			} else if headerName == wsbroadcastserver.HTTPHeaderChainId {
				foundChainId = true
				chainId, err = strconv.ParseUint(headerValue, 0, 64)
				if err != nil {
					return err
				}
				if chainId != bc.chainId {
					log.Error(
						"incorrect chain id when connecting to server feed",
						"expectedChainId",
						bc.chainId,
						"actualChainId",
						chainId,
					)
					return ErrIncorrectChainId
				}
			}
			return nil
		},
		Timeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
		Extensions: extensions,
		NetDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var netDialer net.Dialer
			if network == "tcp" {
				return netDialer.DialContext(ctx, "tcp4", addr)
			}
			return netDialer.DialContext(ctx, network, addr)
		},
	}

	if bc.isShuttingDown() {
		return nil, nil
	}

	conn, br, hs, err := timeoutDialer.Dial(ctx, bc.websocketUrl)
	if errors.Is(err, ErrIncorrectFeedServerVersion) || errors.Is(err, ErrIncorrectChainId) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("broadcast client unable to connect: %w", err)
	}
	if config.RequireChainId && !foundChainId {
		err := conn.Close()
		if err != nil {
			return nil, fmt.Errorf("%w; error closing connection: %w", ErrMissingChainId, err)
		}
		return nil, ErrMissingChainId
	}
	if config.RequireFeedVersion && !foundFeedServerVersion {
		err := conn.Close()
		if err != nil {
			return nil, fmt.Errorf("%w; error closing connection: %w", ErrMissingFeedServerVersion, err)
		}
		return nil, ErrMissingFeedServerVersion
	}

	compressionNegotiated := false
	for _, ext := range hs.Extensions {
		if ext.Equal(deflateExt) {
			compressionNegotiated = true
			break
		}
	}
	if !compressionNegotiated && config.EnableCompression {
		log.Warn("Compression was not negotiated when connecting to feed server, non-critical: node will continue without compression")
	}
	if compressionNegotiated && !config.EnableCompression {
		err := conn.Close()
		if err != nil {
			return nil, fmt.Errorf("error closing connection when negotiated disabled extension: %w", err)
		}
		return nil, errors.New("error dialing feed server: negotiated compression ws extension, but it is disabled")
	}

	var earlyFrameData io.Reader
	if br != nil {
		// Depending on how long the client takes to read the response, there may be
		// data after the WebSocket upgrade response in a single read from the socket,
		// ie WebSocket frames sent by the server. If this happens, Dial returns
		// a non-nil bufio.Reader so that data isn't lost. But beware, this buffered
		// reader is still hooked up to the socket; trying to read past what had already
		// been buffered will do a blocking read on the socket, so we have to wrap it
		// in a LimitedReader.
		earlyFrameData = io.LimitReader(br, int64(br.Buffered()))
	}

	bc.connMutex.Lock()
	if bc.shuttingDown {
		bc.connMutex.Unlock()
		_ = conn.Close()
		return nil, nil
	}
	bc.conn = conn
	bc.compression = compressionNegotiated
	bc.connMutex.Unlock()
	log.Info("Feed connected", "feedServerVersion", feedServerVersion, "chainId", chainId, "requestedSeqNum", nextSeqNum)

	return earlyFrameData, nil
}

func (bc *BroadcastClient) startBackgroundReader(earlyFrameData io.Reader, backoff *reconnectBackoff) {
	bc.LaunchThread(func(ctx context.Context) {
		connected := false
		sourcesDisconnectedGauge.Inc(1)
		flateReader := wsbroadcastserver.NewFlateReader()
		connectedAt := time.Now()
		lastConnectionResetByPeerErrorTime := time.Now().Add(-2 * time.Minute)
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			var msg []byte
			var op ws.OpCode
			var err error
			config := bc.config()
			msg, op, err = wsbroadcastserver.ReadData(ctx, bc.conn, earlyFrameData, config.Timeout, ws.StateClientSide, bc.compression, flateReader)
			if err != nil {
				if bc.isShuttingDown() {
					return
				}
				if strings.Contains(err.Error(), "i/o timeout") {
					log.Error("Server connection timed out without receiving data", "url", bc.websocketUrl, "err", err)
				} else if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					backoff.failureLogLevel()("readData returned EOF", "url", bc.websocketUrl, "opcode", int(op), "failingFor", backoff.failingFor(), "err", err)
				} else if strings.Contains(err.Error(), "connection reset by peer") {
					logLevel := log.Warn
					if time.Since(lastConnectionResetByPeerErrorTime) <= time.Minute {
						logLevel = log.Error
					}
					lastConnectionResetByPeerErrorTime = time.Now()
					logLevel("error calling readData", "url", bc.websocketUrl, "opcode", int(op), "err", err)
				} else {
					log.Error("error calling readData", "url", bc.websocketUrl, "opcode", int(op), "err", err)
				}
				if connected {
					connected = false
					bc.adjustCount(-1)
					sourcesConnectedGauge.Dec(1)
					sourcesDisconnectedGauge.Inc(1)
				}
				_ = bc.conn.Close()

				if err := backoff.wait(ctx, config.ReconnectInitialBackoff, config.ReconnectMaximumBackoff); err != nil {
					return
				}
				earlyFrameData, err = bc.connectWithBackoff(ctx, backoff)
				if err != nil {
					return
				}
				connectedAt = time.Now()
				continue
			}
			// Pings count as reads, so a server that accepts and then drops clients would otherwise reset the backoff on every connection.
			if time.Since(connectedAt) >= minimumHealthyConnection {
				backoff.reset()
			}

			if msg != nil {
				res := message.BroadcastMessage{}
				err = json.Unmarshal(msg, &res)
				if err != nil {
					log.Error("error unmarshalling message", "msg", msg, "err", err)
					continue
				}

				if !connected {
					connected = true
					sourcesDisconnectedGauge.Dec(1)
					sourcesConnectedGauge.Inc(1)
					bc.adjustCount(1)
				}
				if len(res.Messages) > 0 {
					log.Debug("received batch item", "count", len(res.Messages), "first seq", res.Messages[0].SequenceNumber)
				} else if res.ConfirmedSequenceNumberMessage != nil {
					log.Debug("confirmed sequence number", "seq", res.ConfirmedSequenceNumberMessage.SequenceNumber)
				} else {
					log.Debug("received broadcast with no messages populated", "length", len(msg))
				}
				if res.Version == 1 {
					if len(res.Messages) > 0 {
						isValidSignature := true
						for _, message := range res.Messages {
							if message == nil {
								log.Warn("ignoring nil feed message")
								continue
							}

							err := bc.isValidSignature(ctx, message)
							if err != nil {
								log.Error("error validating feed signature", "error", err, "sequence number", message.SequenceNumber)
								isValidSignature = false
								break
							}

							bc.nextSeqNum = message.SequenceNumber + 1
						}
						if !isValidSignature {
							log.Error("error validating one or more feed signatures, skipping the message")
							continue
						}
						if err := bc.txStreamer.AddBroadcastMessages(res.Messages); err != nil {
							if errors.Is(err, TransactionStreamerBlockCreationStopped) {
								log.Info("stopping block creation in broadcast client because transaction streamer has stopped")
								return
							}
							log.Error("Error adding message from Sequencer Feed", "err", err)
						}
					}
					if res.ConfirmedSequenceNumberMessage != nil && bc.confirmedSequenceNumberListener != nil {
						select {
						case bc.confirmedSequenceNumberListener <- res.ConfirmedSequenceNumberMessage.SequenceNumber:
						case <-ctx.Done():
							return
						}
					}
				}
			}
		}
	})
}

func (bc *BroadcastClient) GetDialCount() int64 {
	return bc.dialCount.Load()
}

func (bc *BroadcastClient) isShuttingDown() bool {
	bc.connMutex.Lock()
	defer bc.connMutex.Unlock()
	return bc.shuttingDown
}

func (bc *BroadcastClient) connectWithBackoff(ctx context.Context, backoff *reconnectBackoff) (io.Reader, error) {
	for {
		bc.dialCount.Add(1)
		earlyFrameData, err := bc.connect(ctx, bc.nextSeqNum)
		if err == nil {
			return earlyFrameData, nil
		}
		if isFatalConnectError(err) {
			bc.reportFatalConnectError(ctx, err)
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		config := bc.config()
		if isRateLimited(err) {
			log.Error("rate limit exceeded, please run own local relay because too many nodes are connecting to feed from same IP address",
				"url", bc.websocketUrl, "failingFor", backoff.failingFor(), "err", err)
			backoff.jumpToMaximum(config.ReconnectInitialBackoff, config.ReconnectMaximumBackoff)
		} else {
			backoff.failureLogLevel()("failed to connect to sequencer feed, waiting and retrying", "url", bc.websocketUrl, "failingFor", backoff.failingFor(), "err", err)
		}
		if err := backoff.wait(ctx, config.ReconnectInitialBackoff, config.ReconnectMaximumBackoff); err != nil {
			return nil, err
		}
	}
}

func (bc *BroadcastClient) StopAndWait() {
	log.Debug("closing broadcaster client connection")
	// Cancel before closing so no reader starts after the close, and close before waiting so a blocked read returns.
	bc.StopWaiter.StopOnly()
	bc.connMutex.Lock()
	if !bc.shuttingDown {
		bc.shuttingDown = true
		if bc.conn != nil {
			_ = bc.conn.Close()
		}
	}
	bc.connMutex.Unlock()
	bc.StopWaiter.StopAndWait()
}

func (bc *BroadcastClient) isValidSignature(ctx context.Context, message *message.BroadcastFeedMessage) error {
	if bc.config().Verify.Dangerous.AcceptMissing && bc.sigVerifier == nil {
		// Verifier disabled
		return nil
	}
	hash := message.SignatureHash(bc.chainId)
	return bc.sigVerifier.VerifyHash(ctx, message.Signature, hash)
}
