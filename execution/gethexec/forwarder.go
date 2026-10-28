// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/pflag"

	"github.com/ethereum/go-ethereum/arbitrum"
	"github.com/ethereum/go-ethereum/arbitrum_types"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/timeboost"
	"github.com/offchainlabs/nitro/util/redisutil"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

type ForwarderConfig struct {
	ConnectionTimeout     time.Duration `koanf:"connection-timeout"`
	IdleConnectionTimeout time.Duration `koanf:"idle-connection-timeout"`
	MaxIdleConnections    int           `koanf:"max-idle-connections"`
	RedisUrl              string        `koanf:"redis-url"`
	UpdateInterval        time.Duration `koanf:"update-interval"`
	RetryInterval         time.Duration `koanf:"retry-interval"`
}

var DefaultNodeForwarderConfig = ForwarderConfig{
	ConnectionTimeout:     30 * time.Second,
	IdleConnectionTimeout: 15 * time.Second,
	MaxIdleConnections:    50,
	RedisUrl:              "",
	UpdateInterval:        time.Second,
	RetryInterval:         100 * time.Millisecond,
}

var DefaultSequencerForwarderConfig = ForwarderConfig{
	ConnectionTimeout:     30 * time.Second,
	IdleConnectionTimeout: 60 * time.Second,
	MaxIdleConnections:    100,
	RedisUrl:              "",
	UpdateInterval:        time.Second,
	RetryInterval:         100 * time.Millisecond,
}

func AddOptionsForNodeForwarderConfig(prefix string, f *pflag.FlagSet) {
	AddOptionsForForwarderConfigImpl(prefix, &DefaultNodeForwarderConfig, f)
}

func AddOptionsForSequencerForwarderConfig(prefix string, f *pflag.FlagSet) {
	AddOptionsForForwarderConfigImpl(prefix, &DefaultSequencerForwarderConfig, f)
}

func AddOptionsForForwarderConfigImpl(prefix string, defaultConfig *ForwarderConfig, f *pflag.FlagSet) {
	f.Duration(prefix+".connection-timeout", defaultConfig.ConnectionTimeout, "total time to wait before cancelling connection")
	f.Duration(prefix+".idle-connection-timeout", defaultConfig.IdleConnectionTimeout, "time until idle connections are closed")
	f.Int(prefix+".max-idle-connections", defaultConfig.MaxIdleConnections, "maximum number of idle connections to keep open")
	f.String(prefix+".redis-url", defaultConfig.RedisUrl, "the Redis URL to recommend target via")
	f.Duration(prefix+".update-interval", defaultConfig.UpdateInterval, "forwarding target update interval")
	f.Duration(prefix+".retry-interval", defaultConfig.RetryInterval, "minimal time between update retries")
}

type TxForwarder struct {
	ctx context.Context

	enabled   atomic.Bool
	timeout   time.Duration
	transport *http.Transport

	healthMutex   sync.Mutex
	healthErr     error
	healthChecked time.Time

	targets    []string
	rpcClients []*rpc.Client
	ethClients []*ethclient.Client
}

func NewForwarder(targets []string, config *ForwarderConfig) *TxForwarder {
	dialer := net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 2 * time.Second,
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network == "tcp" {
				return dialer.DialContext(ctx, "tcp4", addr)
			}
			return dialer.DialContext(ctx, network, addr)
		},
		MaxIdleConns:          config.MaxIdleConnections,
		MaxIdleConnsPerHost:   config.MaxIdleConnections,
		IdleConnTimeout:       config.IdleConnectionTimeout,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &TxForwarder{
		targets:   targets,
		timeout:   config.ConnectionTimeout,
		transport: transport,
	}
}

func (f *TxForwarder) ctxWithTimeout() (context.Context, context.CancelFunc) {
	if f.timeout == time.Duration(0) {
		return context.WithCancel(f.ctx)
	}
	return context.WithTimeout(f.ctx, f.timeout)
}

// PublishTransaction relays the submission to the forwarding target over the RPC method the
// mode needs. The caller's context is ignored on purpose: once the target has the tx it may
// sequence it.
func (f *TxForwarder) PublishTransaction(ctx context.Context, tx *types.Transaction, params arbitrum_types.PublishTxnRequestParams) (map[string]interface{}, error) {
	if !f.enabled.Load() {
		return nil, ErrNoSequencer
	}
	switch params.WaitMode {
	case arbitrum_types.ProvisionalReceiptAtExecution:
		// eth_sendRawTransactionSync carries no conditional options.
		if params.Conditional != nil {
			return nil, errors.New("conditional options cannot be forwarded with eth_sendRawTransactionSync")
		}
		return f.forwardSync(tx, params.Timeout)
	case arbitrum_types.FinalReceiptAtCompletion:
		pos, err := f.forwardCompletion(tx, params.Conditional)
		if err != nil {
			return nil, err
		}
		return f.finalReceipt(pos, tx)
	case arbitrum_types.NoReceiptAtCompletion, arbitrum_types.NoReceiptAtAdmission:
		// No RPC method answers at admission: the target answers no earlier than the seal.
		_, err := f.forwardCompletion(tx, params.Conditional)
		return nil, err
	default:
		return nil, fmt.Errorf("unsupported wait mode %v", params.WaitMode)
	}
}

// forwardCompletion sends tx over eth_sendRawTransaction, or eth_sendRawTransactionConditional
// when it carries options, trying the targets in order, and returns the position of the target
// that accepted it; the target answers once the tx is sequenced.
func (f *TxForwarder) forwardCompletion(tx *types.Transaction, options *arbitrum_types.ConditionalOptions) (int, error) {
	ctx, cancelFunc := f.ctxWithTimeout()
	defer cancelFunc()
	for pos, rpcClient := range f.rpcClients {
		var err error
		if options == nil {
			err = f.ethClients[pos].SendTransaction(ctx, tx)
		} else {
			err = arbitrum.SendConditionalTransactionRPC(ctx, rpcClient, tx, options)
		}
		if err == nil {
			return pos, nil
		}
		if returnErr := terminalError(ctx, err); returnErr != nil {
			log.Warn("error forwarding transaction, returning error to client without trying other targets", "target", f.targets[pos], "pos", pos, "total targets", len(f.rpcClients), "err", err, "returning", returnErr)
			return pos, returnErr
		}
		log.Warn("error forwarding transaction, trying next target if available", "target", f.targets[pos], "pos", pos, "total targets", len(f.rpcClients), "err", err)
	}
	log.Error("Failed to publish transaction to any of the forwarding targets", "numTargets", len(f.rpcClients))
	return 0, errors.New("failed to publish transaction to any of the forwarding targets")
}

// finalReceipt reads the receipt of a tx the target at pos has sequenced.
func (f *TxForwarder) finalReceipt(pos int, tx *types.Transaction) (map[string]interface{}, error) {
	ctx, cancelFunc := f.ctxWithTimeout()
	defer cancelFunc()
	var reply map[string]json.RawMessage
	if err := f.rpcClients[pos].CallContext(ctx, &reply, "eth_getTransactionReceipt", tx.Hash()); err != nil {
		return nil, err
	}
	if reply == nil {
		return nil, fmt.Errorf("forwarding target %s has no receipt for sequenced tx %s", f.targets[pos], tx.Hash())
	}
	receipt := make(map[string]interface{}, len(reply))
	for k, v := range reply {
		receipt[k] = v
	}
	return receipt, nil
}

// forwardSync sends eth_sendRawTransactionSync to the forwarding target and relays its reply,
// receipt or error, unchanged.
func (f *TxForwarder) forwardSync(tx *types.Transaction, timeout time.Duration) (map[string]interface{}, error) {
	rawTx, err := tx.MarshalBinary()
	if err != nil {
		return nil, err
	}
	// Like forwardCompletion, ignore the caller's context. The target starts its timeout wait
	// only after it has submitted the tx, which the connection timeout already bounds for a
	// plain send, so allow both; otherwise a sequenced tx could end in a bare deadline error
	// instead of the target's receipt or timeout.
	ctx, cancelFunc := context.WithCancel(f.ctx)
	defer cancelFunc()
	if f.timeout != 0 {
		var cancelTimeout context.CancelFunc
		ctx, cancelTimeout = context.WithTimeout(ctx, f.timeout+timeout)
		defer cancelTimeout()
	}
	timeoutMs := uint64(timeout.Milliseconds()) // #nosec G115 -- geth resolves a positive timeout
	for pos, rpcClient := range f.rpcClients {
		var reply map[string]json.RawMessage
		err := rpcClient.CallContext(ctx, &reply, "eth_sendRawTransactionSync", hexutil.Bytes(rawTx), timeoutMs)
		if err == nil {
			receipt := make(map[string]interface{}, len(reply))
			for k, v := range reply {
				receipt[k] = v
			}
			return receipt, nil
		}
		if returnErr := terminalError(ctx, err); returnErr != nil {
			log.Warn("error forwarding sync transaction, returning error to client without trying other targets", "target", f.targets[pos], "pos", pos, "total targets", len(f.rpcClients), "err", err, "returning", returnErr)
			return nil, returnErr
		}
		log.Warn("error forwarding sync transaction, trying next target if available", "target", f.targets[pos], "pos", pos, "total targets", len(f.rpcClients), "err", err)
	}
	log.Error("Failed to publish sync transaction to any of the forwarding targets", "numTargets", len(f.rpcClients))
	return nil, errors.New("failed to publish transaction to any of the forwarding targets")
}

func (f *TxForwarder) PublishExpressLaneTransaction(inctx context.Context, msg *timeboost.ExpressLaneSubmission) error {
	if !f.enabled.Load() {
		return ErrNoSequencer
	}
	ctx, cancelFunc := f.ctxWithTimeout()
	defer cancelFunc()
	for pos, rpcClient := range f.rpcClients {
		err := sendExpressLaneTransactionRPC(ctx, rpcClient, msg)
		if err == nil {
			return nil
		}
		if returnErr := terminalError(ctx, err); returnErr != nil {
			log.Warn("error forwarding express lane transaction, returning error to client without trying other targets", "target", f.targets[pos], "pos", pos, "total targets", len(f.rpcClients), "err", err, "returning", returnErr)
			return returnErr
		}
		log.Warn("error forwarding express lane transaction, trying next target if available", "target", f.targets[pos], "pos", pos, "total targets", len(f.rpcClients), "err", err)
	}
	log.Error("Failed to publish transaction to any of the forwarding targets", "numTargets", len(f.rpcClients))
	return errors.New("failed to publish transaction to any of the forwarding targets")
}

func sendExpressLaneTransactionRPC(ctx context.Context, rpcClient *rpc.Client, msg *timeboost.ExpressLaneSubmission) error {
	jsonMsg, err := msg.ToJson()
	if err != nil {
		return err
	}
	return rpcClient.CallContext(ctx, nil, "timeboost_sendExpressLaneTransaction", jsonMsg)
}

func (f *TxForwarder) PublishAuctionResolutionTransaction(inctx context.Context, tx *types.Transaction) error {
	if !f.enabled.Load() {
		return ErrNoSequencer
	}
	ctx, cancelFunc := f.ctxWithTimeout()
	defer cancelFunc()
	for pos, rpcClient := range f.rpcClients {
		err := sendAuctionResolutionTransactionRPC(ctx, rpcClient, tx)
		if err == nil {
			return nil
		}
		if returnErr := terminalError(ctx, err); returnErr != nil {
			log.Warn("error forwarding auction resolution transaction, returning error to client without trying other targets", "target", f.targets[pos], "pos", pos, "total targets", len(f.rpcClients), "err", err, "returning", returnErr)
			return returnErr
		}
		log.Warn("error forwarding auction resolution transaction, trying next target if available", "target", f.targets[pos], "pos", pos, "total targets", len(f.rpcClients), "err", err)
	}
	log.Error("Failed to publish transaction to any of the forwarding targets", "numTargets", len(f.rpcClients))
	return errors.New("failed to publish transaction to any of the forwarding targets")
}

func sendAuctionResolutionTransactionRPC(ctx context.Context, rpcClient *rpc.Client, tx *types.Transaction) error {
	return rpcClient.CallContext(ctx, nil, "auctioneer_submitAuctionResolutionTransaction", tx)
}

const cacheUpstreamHealth = 2 * time.Second
const maxHealthTimeout = 10 * time.Second

// CheckHealth returns health of the highest priority forwarding target
func (f *TxForwarder) CheckHealth(inctx context.Context) error {
	// If f.enabled is true, len(f.rpcClients) should always be greater than zero,
	// but better safe than sorry.
	if !f.enabled.Load() || len(f.rpcClients) == 0 {
		return ErrNoSequencer
	}
	f.healthMutex.Lock()
	defer f.healthMutex.Unlock()
	if time.Since(f.healthChecked) > cacheUpstreamHealth {
		timeout := f.timeout
		if timeout == time.Duration(0) || timeout >= maxHealthTimeout {
			timeout = maxHealthTimeout
		}
		ctx, cancelFunc := context.WithTimeout(context.Background(), timeout)
		defer cancelFunc()
		f.healthErr = f.rpcClients[0].CallContext(ctx, nil, "arb_checkPublisherHealth")
		f.healthChecked = time.Now()
	}
	return f.healthErr
}

func (f *TxForwarder) Initialize(inctx context.Context) error {
	if f.ctx == nil {
		f.ctx = inctx
	}
	ctx, cancelFunc := f.ctxWithTimeout()
	defer cancelFunc()
	var targets []string
	var lastError error
	for _, target := range f.targets {
		if target == "" {
			continue
		}
		rpcClient, err := rpc.DialTransport(ctx, target, f.transport)
		if err != nil {
			log.Warn("error initializing a forwarding client in txForwarder", "forwarding url", target, "err", err)
			lastError = err
			continue
		}
		targets = append(targets, target)
		ethClient := ethclient.NewClient(rpcClient)
		f.rpcClients = append(f.rpcClients, rpcClient)
		f.ethClients = append(f.ethClients, ethClient)
	}
	f.targets = targets
	if len(f.rpcClients) > 0 {
		f.enabled.Store(true)
	} else {
		return lastError
	}
	return nil
}

// Disable is not thread-safe vs. Initialize
func (f *TxForwarder) Disable() {
	f.enabled.Store(false)
}

func (f *TxForwarder) Start(ctx context.Context) error {
	return nil
}

func (f *TxForwarder) StopAndWait() {
	for _, ethClient := range f.ethClients {
		ethClient.Close() // internally closes also the rpc client
	}
}

func (f *TxForwarder) Started() bool {
	return true
}

// Returns the URL of the first forwarding target, or an empty string if none are set.
func (f *TxForwarder) PrimaryTarget() string {
	if len(f.targets) == 0 {
		return ""
	}
	return f.targets[0]
}

// terminalError returns nil when the next target should be tried. An rpc.Error is the peer's answer
// to the request, not a failure to reach it, so no other target should be offered the submission,
// unless the peer answered that it isn't sequencing.
func terminalError(ctx context.Context, err error) error {
	var answer rpc.Error
	if errors.As(err, &answer) && !isNoSequencerAnswer(answer) {
		return answer
	}

	// Nothing reachable in time, and err may embed the target URL and its credentials.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}

	return nil
}

func isNoSequencerAnswer(answer rpc.Error) bool {
	return answer.ErrorCode() == noSequencerErrorCode && answer.Error() == ErrNoSequencer.Error()
}

type TxDropper struct{}

func NewTxDropper() *TxDropper {
	return &TxDropper{}
}

var txDropperErr = errors.New("publishing transactions not supported by this endpoint")

func (f *TxDropper) PublishTransaction(ctx context.Context, tx *types.Transaction, params arbitrum_types.PublishTxnRequestParams) (map[string]interface{}, error) {
	return nil, txDropperErr
}

func (f *TxDropper) PublishExpressLaneTransaction(ctx context.Context, msg *timeboost.ExpressLaneSubmission) error {
	return txDropperErr
}

func (f *TxDropper) PublishAuctionResolutionTransaction(ctx context.Context, tx *types.Transaction) error {
	return txDropperErr
}

func (f *TxDropper) CheckHealth(ctx context.Context) error {
	return txDropperErr
}

func (f *TxDropper) Initialize(ctx context.Context) error { return nil }

func (f *TxDropper) Start(ctx context.Context) error { return nil }

func (f *TxDropper) StopAndWait() {}

func (f *TxDropper) Started() bool {
	return true
}

type RedisTxForwarder struct {
	stopwaiter.StopWaiterSafe

	config         *ForwarderConfig
	fallbackTarget string

	errors           int
	currentTarget    string
	redisCoordinator *redisutil.RedisCoordinator

	mtx       sync.RWMutex
	forwarder *TxForwarder
}

func NewRedisTxForwarder(fallbackTarget string, config *ForwarderConfig) *RedisTxForwarder {
	return &RedisTxForwarder{
		config:         config,
		fallbackTarget: fallbackTarget,
	}
}

func (f *RedisTxForwarder) PublishTransaction(ctx context.Context, tx *types.Transaction, params arbitrum_types.PublishTxnRequestParams) (map[string]interface{}, error) {
	forwarder := f.getForwarder()
	if forwarder == nil {
		return nil, ErrNoSequencer
	}
	return forwarder.PublishTransaction(ctx, tx, params)
}

func (f *RedisTxForwarder) PublishExpressLaneTransaction(ctx context.Context, msg *timeboost.ExpressLaneSubmission) error {
	forwarder := f.getForwarder()
	if forwarder == nil {
		return ErrNoSequencer
	}
	return forwarder.PublishExpressLaneTransaction(ctx, msg)
}

func (f *RedisTxForwarder) PublishAuctionResolutionTransaction(ctx context.Context, tx *types.Transaction) error {
	forwarder := f.getForwarder()
	if forwarder == nil {
		return ErrNoSequencer
	}
	return forwarder.PublishAuctionResolutionTransaction(ctx, tx)
}

func (f *RedisTxForwarder) CheckHealth(ctx context.Context) error {
	forwarder := f.getForwarder()
	if forwarder == nil {
		return ErrNoSequencer
	}
	return forwarder.CheckHealth(ctx)
}

// not thread safe vs update and itself
func (f *RedisTxForwarder) Initialize(ctx context.Context) error {
	var err error
	f.redisCoordinator, err = redisutil.NewRedisCoordinator(f.config.RedisUrl, 1)
	if err != nil {
		return fmt.Errorf("unable to create redis coordinator: %w", err)
	}
	f.update(ctx)
	return nil
}

func (f *RedisTxForwarder) retryAfterError() time.Duration {
	f.errors++
	retryIn := f.config.RetryInterval * time.Duration(f.errors)
	if retryIn > f.config.UpdateInterval {
		retryIn = f.config.UpdateInterval
	}
	return retryIn
}

// returns true when retry interval is saturated and there is a fallback url available
func (f *RedisTxForwarder) shouldFallbackToStatic() bool {
	return f.currentTarget == "" ||
		f.config.RetryInterval*time.Duration(f.errors+1) >= f.config.UpdateInterval && f.fallbackTarget != "" && f.fallbackTarget != f.currentTarget
}

func (f *RedisTxForwarder) noError() time.Duration {
	f.errors = 0
	return f.config.UpdateInterval
}

func (f *RedisTxForwarder) getForwarder() *TxForwarder {
	f.mtx.RLock()
	defer f.mtx.RUnlock()
	return f.forwarder
}

func (f *RedisTxForwarder) setForwarder(forwarder *TxForwarder) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	if f.forwarder != nil {
		f.forwarder.Disable()
	}
	f.forwarder = forwarder
}

// not thread safe vs initialize and itself
func (f *RedisTxForwarder) update(ctx context.Context) time.Duration {
	nextUpdateIn := f.noError
	var newSequencerUrl string
	var redisErr error
	if f.redisCoordinator != nil {
		newSequencerUrl, redisErr = f.redisCoordinator.CurrentChosenSequencer(ctx)
		if redisErr == nil && newSequencerUrl == "" {
			log.Info("no sequencer is currently chosen, using recommended sequencer instead")
			newSequencerUrl, redisErr = f.redisCoordinator.RecommendSequencerWantingLockout(ctx)
		}
		if redisErr != nil || newSequencerUrl == "" {
			if f.shouldFallbackToStatic() && f.fallbackTarget != "" {
				log.Warn("coordinator failed to find live sequencer, falling back to static url", "err", redisErr, "fallback", f.fallbackTarget)
				newSequencerUrl = f.fallbackTarget
				nextUpdateIn = f.retryAfterError
			} else {
				log.Warn("coordinator failed to find live sequencer", "err", redisErr)
				return f.retryAfterError()
			}
		}
	} else {
		if f.fallbackTarget != "" {
			log.Warn("redis coordinator not initialized, falling back to static url", "fallback", f.fallbackTarget)
			newSequencerUrl = f.fallbackTarget
		} else {
			// TODO panic? - there is no way to recover from this point
			log.Error("redis coordinator not initialized, no fallback available")
			return f.retryAfterError()
		}
	}
	if newSequencerUrl == f.currentTarget {
		return nextUpdateIn()
	}
	var newForwarder *TxForwarder
	for {
		newForwarder = NewForwarder([]string{newSequencerUrl}, f.config)
		err := newForwarder.Initialize(ctx)
		if err == nil {
			break
		}
		if f.shouldFallbackToStatic() && newSequencerUrl != f.fallbackTarget {
			log.Error("failed to initialize forward agent, falling back to static url", "err", err, "fallback", f.fallbackTarget)
			newSequencerUrl = f.fallbackTarget
			nextUpdateIn = f.retryAfterError
		} else {
			log.Error("failed to initialize forward agent", "err", err)
			return f.retryAfterError()
		}
	}
	f.currentTarget = newSequencerUrl
	f.setForwarder(newForwarder)
	return nextUpdateIn()
}

func (f *RedisTxForwarder) Start(ctx context.Context) error {
	if err := f.StopWaiterSafe.Start(ctx, f); err != nil {
		return err
	}
	if err := f.CallIterativelySafe(f.update); err != nil {
		return fmt.Errorf("failed to start forwarder update thread: %w", err)
	}
	return nil
}

func (f *RedisTxForwarder) StopAndWait() {
	err := f.StopWaiterSafe.StopAndWait()
	if err != nil {
		log.Error("Failed to stop forwarder", "err", err)
	}
	oldForwarder := f.getForwarder()
	if oldForwarder != nil {
		oldForwarder.StopAndWait()
	}
}

func (f *RedisTxForwarder) Started() bool {
	return f.StopWaiterSafe.Started()
}
