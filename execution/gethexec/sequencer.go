// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/pflag"

	"github.com/ethereum/go-ethereum/arbitrum"
	"github.com/ethereum/go-ethereum/arbitrum/filter"
	"github.com/ethereum/go-ethereum/arbitrum_types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode/parent"
	"github.com/offchainlabs/nitro/arbos"
	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbos/l1pricing"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/execution"
	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/execution/gethexec/eventfilter"
	"github.com/offchainlabs/nitro/execution/gethexec/pga"
	"github.com/offchainlabs/nitro/timeboost"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/ctxhelper"
	"github.com/offchainlabs/nitro/util/headerreader"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

var (
	sequencerBacklogGauge                   = metrics.NewRegisteredGauge("arb/sequencer/backlog", nil)
	sequencerQueueGauge                     = metrics.NewRegisteredGauge("arb/sequencer/queue/length", nil)
	sequencerQueueHistogram                 = metrics.NewRegisteredHistogram("arb/sequencer/queue/histogram", nil, metrics.NewBoundedHistogramSample())
	sequencerQueueThrottledCounter          = metrics.NewRegisteredCounter("arb/sequencer/queue/throttled", nil)
	nonceCacheHitCounter                    = metrics.NewRegisteredCounter("arb/sequencer/noncecache/hit", nil)
	nonceCacheMissCounter                   = metrics.NewRegisteredCounter("arb/sequencer/noncecache/miss", nil)
	nonceCacheRejectedCounter               = metrics.NewRegisteredCounter("arb/sequencer/noncecache/rejected", nil)
	nonceCacheClearedCounter                = metrics.NewRegisteredCounter("arb/sequencer/noncecache/cleared", nil)
	nonceFailureCacheSizeGauge              = metrics.NewRegisteredGauge("arb/sequencer/noncefailurecache/size", nil)
	blockCreationTimer                      = metrics.NewRegisteredHistogram("arb/sequencer/block/creation", nil, metrics.NewBoundedHistogramSample())
	successfulBlocksCounter                 = metrics.NewRegisteredCounter("arb/sequencer/block/successful", nil)
	blockTxSizeHistogram                    = metrics.NewRegisteredHistogram("arb/sequencer/block/txsize", nil, metrics.NewBoundedHistogramSample())
	txSizeHistogram                         = metrics.NewRegisteredHistogram("arb/sequencer/transactions/txsize", nil, metrics.NewBoundedHistogramSample())
	txDroppedQueueTimeoutCounter            = metrics.NewRegisteredCounter("arb/sequencer/transactions/dropped/queuetimeout", nil)
	txDroppedCanceledCounter                = metrics.NewRegisteredCounter("arb/sequencer/transactions/dropped/canceled", nil)
	conditionalTxRejectedBySequencerCounter = metrics.NewRegisteredCounter("arb/sequencer/conditionaltx/rejected", nil)
	conditionalTxAcceptedBySequencerCounter = metrics.NewRegisteredCounter("arb/sequencer/conditionaltx/accepted", nil)
	l1GasPriceGauge                         = metrics.NewRegisteredGauge("arb/sequencer/l1gasprice", nil)
	callDataUnitsBacklogGauge               = metrics.NewRegisteredGauge("arb/sequencer/calldataunitsbacklog", nil)
	currentSurplusGauge                     = metrics.NewRegisteredGauge("arb/sequencer/currentsurplus", nil)
	expectedSurplusGauge                    = metrics.NewRegisteredGauge("arb/sequencer/expectedsurplus", nil)
	// number of blocks ended because of block gas limit at least one tx wasn't included in block because of gas limit
	gasLimitedBlocksCounter = metrics.NewRegisteredCounter("arb/sequencer/block/gaslimited", nil)
	// number of blocks ended because of txes data size limit
	dataLimitedBlocksCounter = metrics.NewRegisteredCounter("arb/sequencer/block/datalimited", nil)
	// number of blocks ended because of exhausting the transactions to sequence
	txExhaustedBlocksCounter = metrics.NewRegisteredCounter("arb/sequencer/block/txexhausted", nil)
	// number of blocks ended because the block's time was up with txs still queued
	timeLimitedBlocksCounter = metrics.NewRegisteredCounter("arb/sequencer/block/timelimited", nil)
	// forwarder/pause wait + validation before sequencing an express lane submission
	expressLanePreSequenceWaitHistogram = metrics.NewRegisteredHistogram("arb/sequencer/timeboost/expresslane/presequencewait", nil, metrics.NewBoundedHistogramSample())
	// number of block creation attempts using FIFO ordering
	fifoOrderingCounter = metrics.NewRegisteredCounter("arb/sequencer/ordering/fifo", nil)
	// number of block creation attempts using PGA ordering
	pgaOrderingCounter = metrics.NewRegisteredCounter("arb/sequencer/ordering/pga", nil)
)

type SequencerConfig struct {
	Enable                       bool             `koanf:"enable"`
	MaxBlockSpeed                time.Duration    `koanf:"max-block-speed" reload:"hot"`
	MaxRevertGasReject           uint64           `koanf:"max-revert-gas-reject" reload:"hot"`
	MaxAcceptableTimestampDelta  time.Duration    `koanf:"max-acceptable-timestamp-delta" reload:"hot"`
	PollInterval                 time.Duration    `koanf:"poll-interval" reload:"hot"`
	SenderWhitelist              []string         `koanf:"sender-whitelist"`
	Forwarder                    ForwarderConfig  `koanf:"forwarder"`
	QueueSize                    int              `koanf:"queue-size"`
	QueueTimeout                 time.Duration    `koanf:"queue-timeout" reload:"hot"`
	MaxBlockTxCandidates         int              `koanf:"max-block-tx-candidates" reload:"hot"`
	NonceCacheSize               int              `koanf:"nonce-cache-size" reload:"hot"`
	MaxTxDataSize                int              `koanf:"max-tx-data-size" reload:"hot"`
	NonceFailureCacheSize        int              `koanf:"nonce-failure-cache-size" reload:"hot"`
	NonceFailureCacheExpiry      time.Duration    `koanf:"nonce-failure-cache-expiry" reload:"hot"`
	RejectNoopReplacements       bool             `koanf:"reject-noop-replacements" reload:"hot"`
	ExpectedSurplusGasPriceMode  string           `koanf:"expected-surplus-gas-price-mode"`
	ExpectedSurplusSoftThreshold string           `koanf:"expected-surplus-soft-threshold" reload:"hot"`
	ExpectedSurplusHardThreshold string           `koanf:"expected-surplus-hard-threshold" reload:"hot"`
	EnableProfiling              bool             `koanf:"enable-profiling" reload:"hot"`
	Timeboost                    timeboost.Config `koanf:"timeboost"`
	FIFO                         FIFOConfig       `koanf:"fifo" reload:"hot"`
	PGA                          PGAConfig        `koanf:"pga"`
	Dangerous                    DangerousConfig  `koanf:"dangerous"`
	FilterSetReportingInterval   time.Duration    `koanf:"filter-set-reporting-interval"`
	expectedSurplusSoftThreshold int
	expectedSurplusHardThreshold int
}

type DangerousConfig struct {
	DisableSeqInboxMaxDataSizeCheck bool `koanf:"disable-seq-inbox-max-data-size-check"`
	DisableBlobBaseFeeCheck         bool `koanf:"disable-blob-base-fee-check"`
}

type FIFOConfig struct {
	SizeSamplingMaxExponent uint `koanf:"size-sampling-max-exponent" reload:"hot"`
	SizeSamplingGraceBlocks uint `koanf:"size-sampling-grace-blocks" reload:"hot"`
	SizeSamplingMinTxSize   int  `koanf:"size-sampling-min-tx-size" reload:"hot"`
}

type PGAConfig struct {
	DangerousForceFIFO                 bool   `koanf:"dangerous-force-fifo"`
	RoundsPerBlock                     uint   `koanf:"rounds-per-block"`
	SizePenaltyExponent                uint   `koanf:"size-penalty-exponent"`
	MinPriorityFeePercentBumpToReplace uint64 `koanf:"min-priority-fee-percent-bump-to-replace"`
}

const MaxPGASizePenaltyExponent = 10

const MaxFIFOSizeSamplingExponent = 100

// pgaRoundLength returns the length of a PGA round. It is derived from the
// block time rather than configured directly, so MaxBlockSpeed remains the
// single source of truth.
func pgaRoundLength(maxBlockSpeed time.Duration, roundsPerBlock uint) time.Duration {
	return maxBlockSpeed / arbmath.SaturatingCast[time.Duration](roundsPerBlock)
}

func (c *SequencerConfig) Validate() error {
	if c.MaxBlockSpeed < 5*time.Millisecond {
		return fmt.Errorf("max-block-speed must be greater or equal to 5ms, got %s", c.MaxBlockSpeed)
	}

	for _, address := range c.SenderWhitelist {
		if len(address) == 0 {
			continue
		}
		if !common.IsHexAddress(address) {
			return fmt.Errorf("sequencer sender whitelist entry \"%v\" is not a valid address", address)
		}
	}
	if c.ExpectedSurplusGasPriceMode != "CalldataPrice" &&
		c.ExpectedSurplusGasPriceMode != "BlobPrice" &&
		c.ExpectedSurplusGasPriceMode != "CalldataPrice7623" {
		return fmt.Errorf("undefined expected-surplus-gas-price-mode: %s", c.ExpectedSurplusGasPriceMode)
	}

	var err error
	if c.ExpectedSurplusSoftThreshold != "default" {
		if c.expectedSurplusSoftThreshold, err = strconv.Atoi(c.ExpectedSurplusSoftThreshold); err != nil {
			return fmt.Errorf("invalid expected-surplus-soft-threshold value provided in sequencer config %w", err)
		}
	}
	if c.ExpectedSurplusHardThreshold != "default" {
		if c.expectedSurplusHardThreshold, err = strconv.Atoi(c.ExpectedSurplusHardThreshold); err != nil {
			return fmt.Errorf("invalid expected-surplus-hard-threshold value provided in sequencer config %w", err)
		}
	}
	if c.expectedSurplusSoftThreshold < c.expectedSurplusHardThreshold {
		return errors.New("expected-surplus-soft-threshold cannot be lower than expected-surplus-hard-threshold")
	}
	maxTxDataSize := uint64(c.MaxTxDataSize) // #nosec G115
	if err := arbostypes.ValidateMaxTxDataSize(maxTxDataSize); err != nil {
		return err
	}
	if c.Timeboost.Enable {
		if len(c.Timeboost.AuctionContractAddress) > 0 && !common.IsHexAddress(c.Timeboost.AuctionContractAddress) {
			return fmt.Errorf("invalid timeboost.auction-contract-address \"%v\"", c.Timeboost.AuctionContractAddress)
		}
		if c.Enable {
			if c.Timeboost.RedisUrl == timeboost.DefaultConfig.RedisUrl {
				return errors.New("timeboost is enabled but no redis-url was set")
			}
			if c.Timeboost.MaxFutureSequenceDistance == 0 {
				return errors.New("timeboost max-future-sequence-distance option cannot be zero, it should be set to a positive value")
			}
			if len(c.Timeboost.AuctioneerAddress) > 0 && !common.IsHexAddress(c.Timeboost.AuctioneerAddress) {
				return fmt.Errorf("invalid timeboost.auctioneer-address \"%v\"", c.Timeboost.AuctioneerAddress)
			}
		}
	}
	if c.FilterSetReportingInterval <= 0 {
		return fmt.Errorf("filter-set-reporting-interval must be positive, got %s", c.FilterSetReportingInterval)
	}
	if c.PGA.RoundsPerBlock == 0 {
		return errors.New("pga.rounds-per-block must be at least 1")
	}
	if roundLength := pgaRoundLength(c.MaxBlockSpeed, c.PGA.RoundsPerBlock); roundLength < 5*time.Millisecond {
		return fmt.Errorf("pga round length must be at least 5ms, got %v (max-block-speed %v / pga.rounds-per-block %d)", roundLength, c.MaxBlockSpeed, c.PGA.RoundsPerBlock)
	}
	if c.PGA.SizePenaltyExponent > MaxPGASizePenaltyExponent {
		return fmt.Errorf("pga.size-penalty-exponent must be at most %d, got %d", MaxPGASizePenaltyExponent, c.PGA.SizePenaltyExponent)
	}
	if c.FIFO.SizeSamplingMaxExponent > MaxFIFOSizeSamplingExponent {
		return fmt.Errorf("fifo.size-sampling-max-exponent must be at most %d, got %d", MaxFIFOSizeSamplingExponent, c.FIFO.SizeSamplingMaxExponent)
	}
	if c.FIFO.SizeSamplingMinTxSize < 0 {
		return fmt.Errorf("fifo.size-sampling-min-tx-size must not be negative, got %d", c.FIFO.SizeSamplingMinTxSize)
	}
	if c.FIFO.SizeSamplingMinTxSize > c.MaxTxDataSize {
		return fmt.Errorf("fifo.size-sampling-min-tx-size must be at most max-tx-data-size (%d), got %d", c.MaxTxDataSize, c.FIFO.SizeSamplingMinTxSize)
	}
	if c.PollInterval <= 0 {
		return fmt.Errorf("sequencer poll-interval must be positive, got %v", c.PollInterval)
	}
	if c.MaxBlockTxCandidates <= 0 {
		return fmt.Errorf("sequencer max-block-tx-candidates must be positive, got %d", c.MaxBlockTxCandidates)
	}

	return nil
}

type SequencerConfigFetcher func() *SequencerConfig

var DefaultSequencerConfig = SequencerConfig{
	Enable:                      false,
	MaxBlockSpeed:               time.Millisecond * 250,
	MaxRevertGasReject:          0,
	MaxAcceptableTimestampDelta: time.Hour,
	PollInterval:                10 * time.Millisecond,
	SenderWhitelist:             []string{},
	Forwarder:                   DefaultSequencerForwarderConfig,
	QueueSize:                   1024,
	QueueTimeout:                time.Second * 12,
	MaxBlockTxCandidates:        3000,
	NonceCacheSize:              1024,
	// 95% of the default batch poster limit, leaving 5KB for headers and such
	// This default is overridden for L3 chains in applyChainParameters in cmd/nitro/nitro.go
	MaxTxDataSize:                95000,
	NonceFailureCacheSize:        1024,
	NonceFailureCacheExpiry:      time.Second,
	RejectNoopReplacements:       true,
	ExpectedSurplusGasPriceMode:  "BlobPrice",
	ExpectedSurplusSoftThreshold: "default",
	ExpectedSurplusHardThreshold: "default",
	EnableProfiling:              false,
	Timeboost:                    timeboost.DefaultConfig,
	FIFO:                         DefaultFIFOConfig,
	PGA:                          DefaultPGAConfig,
	Dangerous:                    DefaultDangerousConfig,
	FilterSetReportingInterval:   time.Minute,
}

var DefaultDangerousConfig = DangerousConfig{
	DisableSeqInboxMaxDataSizeCheck: false,
}

var DefaultFIFOConfig = FIFOConfig{
	SizeSamplingMaxExponent: 10,
	SizeSamplingGraceBlocks: 1,
	SizeSamplingMinTxSize:   1024,
}

var DefaultPGAConfig = PGAConfig{
	DangerousForceFIFO:                 false,
	RoundsPerBlock:                     1,
	SizePenaltyExponent:                1,
	MinPriorityFeePercentBumpToReplace: 10,
}

func SequencerConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".enable", DefaultSequencerConfig.Enable, "act and post to l1 as sequencer")
	f.Duration(prefix+".max-block-speed", DefaultSequencerConfig.MaxBlockSpeed, "minimum delay between blocks (sets a maximum speed of block production)")
	f.Uint64(prefix+".max-revert-gas-reject", DefaultSequencerConfig.MaxRevertGasReject, "maximum gas executed in a revert for the sequencer to reject the transaction instead of posting it (anti-DOS)")
	f.Duration(prefix+".max-acceptable-timestamp-delta", DefaultSequencerConfig.MaxAcceptableTimestampDelta, "maximum acceptable time difference between the local time and the latest L1 block's timestamp")
	f.Duration(prefix+".poll-interval", DefaultSequencerConfig.PollInterval, "interval the sequencer waits before re-checking for pending work when idle")
	f.StringSlice(prefix+".sender-whitelist", DefaultSequencerConfig.SenderWhitelist, "comma separated whitelist of authorized senders (if empty, everyone is allowed)")
	AddOptionsForSequencerForwarderConfig(prefix+".forwarder", f)
	timeboost.AddOptions(prefix+".timeboost", f)
	FIFOAddOptions(prefix+".fifo", f)
	PGAAddOptions(prefix+".pga", f)

	DangerousAddOptions(prefix+".dangerous", f)
	f.Int(prefix+".queue-size", DefaultSequencerConfig.QueueSize, "size of the pending tx queue")
	f.Duration(prefix+".queue-timeout", DefaultSequencerConfig.QueueTimeout, "maximum amount of time transaction can wait in queue")
	f.Int(prefix+".max-block-tx-candidates", DefaultSequencerConfig.MaxBlockTxCandidates, "maximum number of queued transactions considered for a block at the same time (e.g., during a single PGA round)")
	f.Int(prefix+".nonce-cache-size", DefaultSequencerConfig.NonceCacheSize, "size of the tx sender nonce cache")
	f.Int(prefix+".max-tx-data-size", DefaultSequencerConfig.MaxTxDataSize, "maximum transaction size the sequencer will accept")
	f.Int(prefix+".nonce-failure-cache-size", DefaultSequencerConfig.NonceFailureCacheSize, "number of transactions with too high of a nonce to keep in memory while waiting for their predecessor")
	f.Duration(prefix+".nonce-failure-cache-expiry", DefaultSequencerConfig.NonceFailureCacheExpiry, "maximum amount of time to wait for a predecessor before rejecting a tx with nonce too high")
	f.Bool(prefix+".reject-noop-replacements", DefaultSequencerConfig.RejectNoopReplacements, "reject a transaction whose sender and nonce are already pending, unless PGA ordering is active and it bumps the fees of the queued one")
	f.String(prefix+".expected-surplus-gas-price-mode", DefaultSequencerConfig.ExpectedSurplusGasPriceMode, "gas price setting to be used in calculating estimated surplus. Allowed values- CalldataPrice, BlobPrice and CalldataPrice7523")
	f.String(prefix+".expected-surplus-soft-threshold", DefaultSequencerConfig.ExpectedSurplusSoftThreshold, "if expected surplus is lower than this value, warnings are posted")
	f.String(prefix+".expected-surplus-hard-threshold", DefaultSequencerConfig.ExpectedSurplusHardThreshold, "if expected surplus is lower than this value, new incoming transactions will be denied")
	f.Bool(prefix+".enable-profiling", DefaultSequencerConfig.EnableProfiling, "enable CPU profiling and tracing")
	f.Duration(prefix+".filter-set-reporting-interval", DefaultSequencerConfig.FilterSetReportingInterval, "interval at which the active sequencer reports its current address-filter set ids to the filtering-report service")
}

func DangerousAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".disable-seq-inbox-max-data-size-check", DefaultDangerousConfig.DisableSeqInboxMaxDataSizeCheck, "DANGEROUS! disables nitro checks on sequencer MaxTxDataSize against the sequencer inbox MaxDataSize")
	f.Bool(prefix+".disable-blob-base-fee-check", DefaultDangerousConfig.DisableBlobBaseFeeCheck, "DANGEROUS! disables nitro checks on sequencer for blob base fee")
}

func FIFOAddOptions(prefix string, f *pflag.FlagSet) {
	f.Uint(prefix+".size-sampling-max-exponent", DefaultFIFOConfig.SizeSamplingMaxExponent, "cap on the exponent k of the FIFO size sampling, which admits a transaction with probability ((max-tx-data-size - txSize) / max-tx-data-size)^k; k grows by one for each consecutive block that ended for data size beyond size-sampling-grace-blocks; 0 disables the sampling")
	f.Uint(prefix+".size-sampling-grace-blocks", DefaultFIFOConfig.SizeSamplingGraceBlocks, "the FIFO size sampling starts once more than this many consecutive blocks ended for data size")
	f.Int(prefix+".size-sampling-min-tx-size", DefaultFIFOConfig.SizeSamplingMinTxSize, "transactions up to this many bytes are always admitted by the FIFO size sampling")
}

func PGAAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".dangerous-force-fifo", DefaultPGAConfig.DangerousForceFIFO, "force FIFO transaction ordering even when the chain collects tips, disabling the priority gas auction (PGA)")
	f.Uint(prefix+".rounds-per-block", DefaultPGAConfig.RoundsPerBlock, "number of PGA rounds per block; the round length is max-block-speed divided by this value")
	f.Uint(prefix+".size-penalty-exponent", DefaultPGAConfig.SizePenaltyExponent, "exponent k of the factor ((max-tx-data-size - txSize) / max-tx-data-size)^k that scales the PGA round boost of transactions deferred by a block that ended for data size; 0 disables the penalty")
	f.Uint64(prefix+".min-priority-fee-percent-bump-to-replace", DefaultPGAConfig.MinPriorityFeePercentBumpToReplace, "minimum bump in percent of both the priority fee and the fee cap over a pending transaction with the same nonce for the sequencer to queue a replacement")
}

func EventFilterAddOptions(prefix string, f *pflag.FlagSet) {
	f.String(prefix+".path", "", "path to JSON file containing event filter rules")
}

type orderingStrategy int32

const (
	orderingStrategyUninitialized orderingStrategy = iota
	orderingStrategyFIFO
	orderingStrategyPGA
)

func (o orderingStrategy) String() string {
	switch o {
	case orderingStrategyUninitialized:
		return "uninitialized"
	case orderingStrategyFIFO:
		return "FIFO"
	case orderingStrategyPGA:
		return "PGA"
	default:
		return "unknown"
	}
}

// submissionResult is the single outcome of a transaction submission: the execution details
// (WaitForExecution only) or the error that ended the submission.
type submissionResult struct {
	Value *arbos.TxExecution
	Err   error
}

// errExecutionNotObserved reports a WaitForExecution submission that completed without a local
// execution result, for example because the transaction was forwarded to another sequencer
// after being queued here.
var errExecutionNotObserved = errors.New("transaction completed without a local execution result")

type txQueueItem struct {
	tx      *types.Transaction
	txSize  int // size in bytes of the marshalled transaction
	options *arbitrum_types.ConditionalOptions
	// resultChan receives the submission's single result; see publishResult.
	resultChan     chan<- submissionResult
	returnedResult *atomic.Bool
	// done is closed on the terminal result: the tx is in a committed block, or was dropped.
	// It fires once per item, after any early execution answer; see returnResultMaybeLog.
	done      chan struct{}
	completed *atomic.Bool
	// waitMode says what the submitter waits for: the terminal result (WaitForCompletion) or
	// the first of execution and terminal result (WaitForExecution).
	waitMode            arbitrum_types.TxWaitMode
	ctx                 context.Context
	firstAppearance     time.Time
	isTimeboosted       bool
	isAuctionResolution bool
	blockStamp          uint64 // block number at which timeboosted tx was added to the txQueue
	// Must be a pointer: queue items get copied around, so mutations would otherwise hit a copy.
	// Must be non-nil: bare literals nil-panic in GetPriority.
	*pga.PGAState
}

func newBaseTxQueueItem(tx *types.Transaction) txQueueItem {
	return txQueueItem{
		tx:             tx,
		PGAState:       &pga.PGAState{},
		returnedResult: &atomic.Bool{},
		resultChan:     make(chan submissionResult, 1),
		done:           make(chan struct{}),
		completed:      &atomic.Bool{},
	}
}

func newTxQueueItem(
	ctx context.Context,
	tx *types.Transaction,
	options *arbitrum_types.ConditionalOptions,
	resultChan chan<- submissionResult,
	waitMode arbitrum_types.TxWaitMode,
) txQueueItem {
	item := newBaseTxQueueItem(tx)
	item.txSize = int(tx.Size()) // #nosec G115
	item.options = options
	item.resultChan = resultChan
	item.waitMode = waitMode
	item.ctx = ctx
	item.firstAppearance = time.Now()
	return item
}

// newRegularTxQueueItem returns a queue item for a regular (possibly timeboosted) transaction.
func newRegularTxQueueItem(
	ctx context.Context,
	tx *types.Transaction,
	options *arbitrum_types.ConditionalOptions,
	resultChan chan<- submissionResult,
	waitMode arbitrum_types.TxWaitMode,
	isTimeboosted bool,
	blockStamp uint64,
) txQueueItem {
	item := newTxQueueItem(ctx, tx, options, resultChan, waitMode)
	item.isTimeboosted = isTimeboosted
	item.blockStamp = blockStamp
	return item
}

// newAuctionResolutionTxQueueItem returns a queue item for an auction resolution transaction.
// Nothing reads its result, so it gets a throwaway buffered channel, and no submitter can
// abandon it, so its ctx is context.Background.
func newAuctionResolutionTxQueueItem(tx *types.Transaction) txQueueItem {
	item := newTxQueueItem(context.Background(), tx, nil, make(chan submissionResult, 1), arbitrum_types.WaitForCompletion)
	item.isAuctionResolution = true
	return item
}

// publishResult delivers the submission's single result, reporting whether it won; later
// results are dropped. The channel has capacity one and is closed after the send, so the
// submitter never blocks the sequencer and never waits on a settled item.
func (i *txQueueItem) publishResult(res submissionResult) bool {
	if i.returnedResult.Swap(true) {
		return false
	}
	i.resultChan <- res
	close(i.resultChan)
	return true
}

// returnResultMaybeLog reports the terminal result and closes done. This is the one point
// every path goes through (block completion, rejection, queue timeout, forwarding, shutdown).
// For a WaitForExecution item the result itself only matters if nothing was published at
// execution time; a nil error then means the tx completed somewhere this node could not
// observe. A second terminal call is a bug and is logged when outputLog is set.
func (i *txQueueItem) returnResultMaybeLog(err error, outputLog bool) {
	if i.completed.Swap(true) {
		if outputLog {
			log.Error("attempting to return result to already finished queue item", "err", err)
		}
		return
	}
	defer close(i.done)
	if errors.Is(err, context.DeadlineExceeded) {
		txDroppedQueueTimeoutCounter.Inc(1)
	} else if errors.Is(err, context.Canceled) {
		txDroppedCanceledCounter.Inc(1)
	}
	if err == nil && i.waitMode == arbitrum_types.WaitForExecution {
		err = errExecutionNotObserved
	}
	i.publishResult(submissionResult{Err: err})
}

func (i *txQueueItem) returnResult(err error) {
	i.returnResultMaybeLog(err, false)
}

type nonceCache struct {
	cache *containers.LruCache[common.Address, uint64]
	block common.Hash
	dirty *types.Header
}

func newNonceCache(size int) *nonceCache {
	return &nonceCache{
		cache: containers.NewLruCache[common.Address, uint64](size),
		block: common.Hash{},
		dirty: nil,
	}
}

func (c *nonceCache) matches(header *types.Header) bool {
	if c.dirty != nil {
		// Note, even though the of the header changes, c.dirty points to the
		// same header, hence hashes will be the same and this check will pass.
		return headerreader.HeadersEqual(c.dirty, header)
	}
	return c.block == header.ParentHash
}

func (c *nonceCache) Reset(block common.Hash) {
	if c.cache.Len() > 0 {
		nonceCacheClearedCounter.Inc(1)
	}
	c.cache.Clear()
	c.block = block
	c.dirty = nil
}

func (c *nonceCache) BeginNewBlock() {
	if c.dirty != nil {
		c.Reset(common.Hash{})
	}
}

func (c *nonceCache) Get(header *types.Header, statedb *state.StateDB, addr common.Address) uint64 {
	if !c.matches(header) {
		c.Reset(header.ParentHash)
	}
	nonce, ok := c.cache.Get(addr)
	if ok {
		nonceCacheHitCounter.Inc(1)
		return nonce
	}
	nonceCacheMissCounter.Inc(1)
	nonce = statedb.GetNonce(addr)
	c.cache.Add(addr, nonce)
	return nonce
}

func (c *nonceCache) Update(header *types.Header, addr common.Address, nonce uint64) {
	if !c.matches(header) {
		c.Reset(header.ParentHash)
	}
	c.dirty = header
	c.cache.Add(addr, nonce)
}

func (c *nonceCache) Finalize(block *types.Block) {
	// Note: we don't use c.matches here because the header will have changed
	if c.block == block.ParentHash() {
		c.block = block.Hash()
		c.dirty = nil
	} else {
		c.Reset(block.Hash())
	}
}

func (c *nonceCache) Caching() bool {
	return c.cache != nil && c.cache.Size() > 0
}

func (c *nonceCache) Resize(newSize int) {
	c.cache.Resize(newSize)
}

type synchronizedTxQueue struct {
	queue containers.Queue[txQueueItem]
	mutex sync.RWMutex
}

func (q *synchronizedTxQueue) Push(item txQueueItem) {
	q.mutex.Lock()
	q.queue.Push(item)
	q.mutex.Unlock()
}

func (q *synchronizedTxQueue) Pop() txQueueItem {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	return q.queue.Pop()

}

func (q *synchronizedTxQueue) Len() int {
	q.mutex.RLock()
	defer q.mutex.RUnlock()
	return q.queue.Len()
}

type pendingQueueItemsResults struct {
	block *types.Block
	hooks *FullSequencingHooks
}

var _ txOrdererSequencer = (*Sequencer)(nil)

type Sequencer struct {
	stopwaiter.StopWaiter

	execEngine         *ExecutionEngine
	txQueue            chan txQueueItem
	txRetryQueue       synchronizedTxQueue
	l1Reader           *headerreader.HeaderReader
	config             SequencerConfigFetcher
	senderWhitelist    map[common.Address]struct{}
	nonceCache         *nonceCache
	nonceFailures      *nonceFailureCache
	pendingTxs         *pendingTxs
	expressLaneService *timeboost.ExpressLaneService
	parentChain        *parent.ParentChain

	L1BlockAndTimeMutex sync.Mutex
	l1BlockNumber       atomic.Uint64
	l1Timestamp         uint64

	forwarderMutex sync.Mutex
	isActive       bool
	forwarder      *TxForwarder

	// activeUntil is the consensus chosen-sequencer deadline pushed via
	// SetActiveUntil. Nil means no coordinator signal was ever received
	// (coordinator-less setups), which CheckHealth treats as healthy.
	activeUntil atomic.Pointer[time.Time]

	expectedSurplusMutex              sync.RWMutex
	expectedSurplus                   int64
	expectedSurplusUpdated            bool
	expectedSurplusFailureCount       int
	auctioneerAddr                    common.Address
	timeboostAuctionResolutionTxQueue chan txQueueItem

	pendingQueueItemsResults *pendingQueueItemsResults
	createBlockMutex         sync.Mutex
	dataLimitedBlockStreak   uint

	pendingDelayedMsgCommit bool

	eventFilter *eventfilter.EventFilter
	// Set once at construction; atomic only so the test-only setter can swap
	// it while background readers (e.g. the filter-set reporting loop) run.
	addressFilterService     atomic.Pointer[addressfilter.FilterService]
	pendingFilteredTxReports []addressfilter.FilteredTxReport

	// sequencingState tracks turn alternation between regular tx and delayed
	// message sequencing.
	sequencingState sequencingState

	// The tx orderer of the block under construction,
	// set for the duration of createBlockWithTxOrderer; guarded by createBlockMutex.
	blockTxOrderer containers.Option[txOrderer]

	// Strategy the latest block attempt chose from its parent state, so it flips one block
	// after a collect-tips change. Tx admission reads it.
	orderingStrategy containers.AtomicEnum[orderingStrategy]

	// blockThrottlesForTesting, when non-nil, records the throttle chosen after each produced
	// block, letting tests assert the block pacing without timing block arrivals. Keyed by
	// block hash; guarded by createBlockMutex.
	blockThrottlesForTesting map[common.Hash]time.Duration
}

func NewSequencer(
	execEngine *ExecutionEngine,
	l1Reader *headerreader.HeaderReader,
	configFetcher SequencerConfigFetcher,
	parentChain *parent.ParentChain,
	eventFilter *eventfilter.EventFilter,
	addressFilterService *addressfilter.FilterService,
) (*Sequencer, error) {
	config := configFetcher()
	if err := config.Validate(); err != nil {
		return nil, err
	}
	senderWhitelist := make(map[common.Address]struct{})
	for _, address := range config.SenderWhitelist {
		if len(address) == 0 {
			continue
		}
		senderWhitelist[common.HexToAddress(address)] = struct{}{}
	}

	s := &Sequencer{
		execEngine:                        execEngine,
		txQueue:                           make(chan txQueueItem, config.QueueSize),
		l1Reader:                          l1Reader,
		config:                            configFetcher,
		senderWhitelist:                   senderWhitelist,
		nonceCache:                        newNonceCache(config.NonceCacheSize),
		pendingTxs:                        newPendingTxs(config.PGA.MinPriorityFeePercentBumpToReplace),
		l1Timestamp:                       0,
		isActive:                          false,
		parentChain:                       parentChain,
		timeboostAuctionResolutionTxQueue: make(chan txQueueItem, 10), // There should never be more than 1 outstanding auction resolutions
		eventFilter:                       eventFilter,
	}
	s.addressFilterService.Store(addressFilterService)
	s.nonceFailures = newNonceFailureCache(
		config.NonceCacheSize,
		func() time.Duration { return configFetcher().NonceFailureCacheExpiry },
	)
	s.Pause()
	execEngine.SetEventFilter(eventFilter)
	return s, nil
}

func (s *Sequencer) FilteringReady() bool {
	service := s.addressFilterService.Load()
	if service == nil {
		return true
	}
	return service.AllFilesLoaded()
}

func (s *Sequencer) buildFilteredTxReport(tx *types.Transaction, header *types.Header, filteredAddresses []filter.FilteredAddressRecord, positionInBlock int) {
	if s.execEngine.filteringReportRPCClient == nil {
		return
	}
	txRLP, err := tx.MarshalBinary()
	if err != nil {
		// MarshalBinary should essentially never fail for a well-formed transaction already
		// in memory. We log instead of returning an error so that the caller can return a
		// plain ErrSeqFilter, avoiding exposure of internal operation errors (e.g.
		// marshalling failures) to end users.
		log.Error("failed to marshal transaction for filtered tx report", "err", err, "txHash", tx.Hash())
		return
	}
	report := addressfilter.FilteredTxReport{
		ID:                uuid.Must(uuid.NewV7()).String(),
		TxHash:            tx.Hash(),
		TxRLP:             txRLP,
		FilteredAddresses: filteredAddresses,
		ChainID:           s.execEngine.bc.Config().ChainID.Uint64(),
		BlockNumber:       header.Number.Uint64(),
		ParentBlockHash:   header.ParentHash,
		PositionInBlock:   uint64(positionInBlock), // #nosec G115
		FilteredAt:        time.Now().UTC(),
		IsDelayed:         false,
		DelayedReportData: nil,
	}
	s.pendingFilteredTxReports = append(s.pendingFilteredTxReports, report)
}

// PublishTransaction submits tx and returns once it is in a committed block or finally
// rejected: the queued tx lives for the queue timeout, is withdrawn if parentCtx ends before
// it is answered, and the result arrives on the item's result channel. This is submitLocally
// with arbitrum_types.WaitForCompletion and no request timeout.
func (s *Sequencer) PublishTransaction(parentCtx context.Context, tx *types.Transaction, options *arbitrum_types.ConditionalOptions) error {
	forwarder := s.getForwarder()
	if forwarder != nil {
		err := forwarder.PublishTransaction(parentCtx, tx, options)
		if !errors.Is(err, ErrNoSequencer) {
			return err
		}
	}

	res, err := s.submitLocally(parentCtx, tx, options, arbitrum_types.WaitForCompletion, 0)
	if err != nil {
		return err
	}
	return res.Err
}

// PublishTransactionWithReceipt forwards while this sequencer is on standby; the live
// sequencer's own handler then picks the wait mode. Locally, WaitForExecution answers as
// soon as the tx has executed, with its provisional receipt; WaitForCompletion sequences the
// tx as PublishTransaction does and answers with the final receipt, which the chain already
// holds by then. It never returns (nil, nil). params.Timeout bounds the wait and withdraws a
// tx that has not been answered; zero means no request bound, but the queue timeout and the
// abort deadline of submitLocally still apply.
func (s *Sequencer) PublishTransactionWithReceipt(ctx context.Context, tx *types.Transaction, params arbitrum_types.PublishTxnRequestParams) (map[string]interface{}, error) {
	if forwarder := s.getForwarder(); forwarder != nil {
		receipt, err := forwarder.PublishTransactionWithReceipt(ctx, tx, params)
		// ErrNoSequencer: the forwarder was disabled before sending, so the tx is not sent yet.
		if !errors.Is(err, ErrNoSequencer) {
			return receipt, err
		}
	}

	res, err := s.submitLocally(ctx, tx, nil, params.WaitMode, params.Timeout)
	if err != nil {
		return nil, err
	}
	if res.Err != nil {
		return nil, res.Err
	}
	if params.WaitMode != arbitrum_types.WaitForExecution {
		return s.finalReceipt(ctx, tx)
	}
	if res.Value == nil {
		return nil, errors.New("execution result carried no details")
	}
	return marshalProvisionalReceipt(res.Value, s.execEngine.bc.Config()), nil
}

func (s *Sequencer) submitLocally(ctx context.Context, tx *types.Transaction, options *arbitrum_types.ConditionalOptions, mode arbitrum_types.TxWaitMode, timeout time.Duration) (submissionResult, error) {
	config := s.config()
	release := func() {}
	if config.RejectNoopReplacements {
		sender, err := types.Sender(s.currentSigner(), tx)
		if err != nil {
			return submissionResult{}, err
		}
		release, err = s.pendingTxs.admit(sender, tx, s.orderingStrategy.Load())
		if err != nil {
			return submissionResult{}, err
		}
	}

	queueTimeout := config.QueueTimeout
	// The item outlives the request: its ctx is bounded by the queue timeout alone (plus the
	// express lane delay) and ends through finish, run by this function when it returns
	// without an answer, or by the watcher once the item has its terminal result. The item
	// ctx is canceled before the nonce is released, or a new submission could be admitted
	// while the drain still sees the old copy as live.
	itemCtx, cancelItem := context.WithTimeout(context.Background(), queueTimeout+config.Timeboost.ExpressLaneAdvantage)
	finish := func() {
		cancelItem()
		release()
	}

	waitCtx, cancelWait := ctxhelper.WithTimeoutOrCancel(ctx, timeout)
	defer cancelWait()

	resultChan := make(chan submissionResult, 1)
	item, err := s.publishTransactionToQueue(waitCtx, itemCtx, tx, options, resultChan, mode, false /* delay tx if express lane is active */)
	if err != nil {
		finish()
		return submissionResult{}, err
	}

	now := time.Now()
	// Just to be safe, make sure we don't run over twice the queue timeout
	abortCtx, cancelAbort := ctxhelper.WithTimeoutOrCancel(ctx, queueTimeout*2)
	defer cancelAbort()

	select {
	case res := <-resultChan:
		s.finishWhenDone(item, finish, queueTimeout*2)
		return res, nil
	case <-waitCtx.Done():
		finish() // withdraws a tx that has not been answered
		return submissionResult{}, waitCtx.Err()
	case <-abortCtx.Done():
		finish()
		err := abortCtx.Err()
		if ctx.Err() == nil {
			// If we've hit the abort deadline (as opposed to ctx being canceled), something went wrong.
			log.Warn("Transaction sequencing hit abort deadline", "err", err, "submittedAt", now, "queueTimeout", queueTimeout*2, "txHash", tx.Hash())
		}
		return submissionResult{}, err
	}
}

// finishWhenDone runs finish once item has its terminal result: inline when it already has
// (a WaitForCompletion answer is the terminal result), otherwise from a tracked goroutine
// that also gives up after timeout or when the sequencer stops, so an item lost inside block
// creation cannot hold its nonce entry forever.
func (s *Sequencer) finishWhenDone(item txQueueItem, finish func(), timeout time.Duration) {
	select {
	case <-item.done:
		finish()
		return
	default:
	}
	err := s.LaunchThreadSafe(func(ctx context.Context) {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-item.done:
		case <-timer.C:
			log.Warn("queued transaction never reported its terminal result", "txHash", item.tx.Hash(), "timeout", timeout)
		case <-ctx.Done():
		}
		finish()
	})
	if err != nil {
		// The sequencer is stopping; its shutdown drain answers every queued item.
		finish()
	}
}

// finalReceipt renders the receipt of a tx whose block this node has already appended, as
// eth_getTransactionReceipt would. The block's receipts, header and tx lookup index are
// written together when the block is appended, before the sequencing turn ends, so a miss
// here is a bug rather than something to wait for.
func (s *Sequencer) finalReceipt(ctx context.Context, tx *types.Transaction) (map[string]interface{}, error) {
	bc := s.execEngine.bc
	lookup, _ := bc.GetCanonicalTransaction(tx.Hash())
	if lookup == nil {
		return nil, fmt.Errorf("sequenced tx %s is not in the canonical chain", tx.Hash())
	}
	receipt, err := bc.GetCanonicalReceipt(tx, lookup.BlockHash, lookup.BlockIndex, lookup.Index)
	if err != nil {
		return nil, err
	}
	header := bc.GetHeaderByHash(lookup.BlockHash)
	if header == nil {
		return nil, fmt.Errorf("header of block %s is missing", lookup.BlockHash)
	}
	var blockMetadata common.BlockMetadata
	if msgIdx, err := s.execEngine.BlockNumberToMessageIndex(lookup.BlockIndex); err == nil {
		// Missing metadata only drops the timeboosted field, as eth_getTransactionReceipt does.
		blockMetadata, _ = s.execEngine.BlockMetadataAtMessageIndex(ctx, msgIdx)
	}
	arbosVersion := types.DeserializeHeaderExtraInformation(header).ArbOSFormatVersion
	signer := types.MakeSigner(bc.Config(), header.Number, header.Time, arbosVersion)
	return arbitrum.MarshalReceipt(receipt, lookup.BlockHash, lookup.BlockIndex, signer, tx, int(lookup.Index), bc.Config(), header, blockMetadata), nil // #nosec G115
}

func (s *Sequencer) PublishAuctionResolutionTransaction(ctx context.Context, tx *types.Transaction) error {
	if !s.config().Timeboost.Enable {
		return errors.New("timeboost not enabled")
	}

	forwarder := s.getForwarder()
	if forwarder != nil {
		err := forwarder.PublishAuctionResolutionTransaction(ctx, tx)
		if !errors.Is(err, ErrNoSequencer) {
			return err
		}
	}

	arrivalTime := time.Now()
	auctioneerAddr := s.auctioneerAddr
	if auctioneerAddr == (common.Address{}) {
		return errors.New("invalid auctioneer address")
	}
	if tx.To() == nil {
		return errors.New("transaction has no recipient")
	}
	if *tx.To() != s.expressLaneService.AuctionContractAddr() {
		return fmt.Errorf("transaction recipient %#x is not the auction contract %#x", *tx.To(), s.expressLaneService.AuctionContractAddr())
	}
	signer := types.LatestSigner(s.execEngine.bc.Config())
	sender, err := types.Sender(signer, tx)
	if err != nil {
		return err
	}
	if sender != auctioneerAddr {
		return fmt.Errorf("sender %#x is not the auctioneer address %#x", sender, auctioneerAddr)
	}
	roundTimingInfo := s.expressLaneService.GetRoundTimingInfo()
	if !roundTimingInfo.IsWithinAuctionCloseWindow(arrivalTime) {
		return fmt.Errorf("transaction arrival time not within auction closure window: %v", arrivalTime)
	}
	// The queues are no longer drained after the sequencer is stopped; reject
	// the tx instead of parking it.
	if s.Stopped() {
		return ErrNoSequencer
	}
	log.Info("Prioritizing auction resolution transaction from auctioneer", "txHash", tx.Hash().Hex())
	s.timeboostAuctionResolutionTxQueue <- newAuctionResolutionTxQueueItem(tx)
	return nil
}

func (s *Sequencer) PublishExpressLaneTransaction(ctx context.Context, msg *timeboost.ExpressLaneSubmission) error {
	if !s.config().Timeboost.Enable {
		return errors.New("timeboost not enabled")
	}

	preSequenceWaitStart := time.Now()
	forwarder := s.getForwarder()
	if forwarder != nil {
		return forwarder.PublishExpressLaneTransaction(ctx, msg)
	}

	if s.expressLaneService == nil {
		return errors.New("express lane service not enabled")
	}
	if err := s.expressLaneService.ValidateExpressLaneTx(msg); err != nil {
		return err
	}

	forwarder = s.getForwarder()
	if forwarder != nil {
		return forwarder.PublishExpressLaneTransaction(ctx, msg)
	}
	expressLanePreSequenceWaitHistogram.Update(time.Since(preSequenceWaitStart).Microseconds())

	return s.expressLaneService.SequenceExpressLaneSubmission(msg)
}

// PublishTimeboostedTransaction queues an express lane tx. The express lane service only
// needs the enqueue result, so nothing reads the result channel, and queueCtx bounds both
// the enqueue and the queued tx's life.
func (s *Sequencer) PublishTimeboostedTransaction(queueCtx context.Context, tx *types.Transaction, options *arbitrum_types.ConditionalOptions) error {
	resultChan := make(chan submissionResult, 1)
	_, err := s.publishTransactionToQueue(queueCtx, queueCtx, tx, options, resultChan, arbitrum_types.WaitForCompletion, true)
	return err
}

// Must build the same signer as TxPreChecker.PublishTransaction.
func (s *Sequencer) currentSigner() types.Signer {
	header := s.execEngine.bc.CurrentBlock()
	arbosVersion := types.DeserializeHeaderExtraInformation(header).ArbOSFormatVersion
	return types.MakeSigner(s.execEngine.bc.Config(), header.Number, header.Time, arbosVersion)
}

// publishTransactionToQueue is the single queueing path behind every submission variant.
// enqueueCtx bounds the send on the queue; itemCtx is the queued tx's life, checked by the
// drain. resultChan and mode are stored on the item, see txQueueItem. It returns the queued
// item so the submitter can watch its terminal result.
func (s *Sequencer) publishTransactionToQueue(enqueueCtx, itemCtx context.Context, tx *types.Transaction, options *arbitrum_types.ConditionalOptions, resultChan chan<- submissionResult, mode arbitrum_types.TxWaitMode, isExpressLaneController bool) (txQueueItem, error) {
	config := s.config()
	// Only try to acquire Rlock and check for hard threshold if l1reader is not nil
	// And hard threshold was enabled, this prevents spamming of read locks when not needed
	if s.l1Reader != nil && config.ExpectedSurplusHardThreshold != "default" {
		s.expectedSurplusMutex.RLock()
		belowThreshold := s.expectedSurplusUpdated && s.expectedSurplus < int64(config.expectedSurplusHardThreshold)
		s.expectedSurplusMutex.RUnlock()
		if belowThreshold {
			return txQueueItem{}, errors.New("currently not accepting transactions due to expected surplus being below threshold")
		}
	}

	sequencerBacklogGauge.Inc(1)
	defer sequencerBacklogGauge.Dec(1)

	if len(s.senderWhitelist) > 0 {
		signer := types.LatestSigner(s.execEngine.bc.Config())
		sender, err := types.Sender(signer, tx)
		if err != nil {
			return txQueueItem{}, err
		}
		_, authorized := s.senderWhitelist[sender]
		if !authorized {
			return txQueueItem{}, errors.New("transaction sender is not on the whitelist")
		}
	}
	if tx.Type() >= types.ArbitrumDepositTxType || tx.Type() == types.BlobTxType {
		// Should be unreachable for Arbitrum types due to UnmarshalBinary not accepting Arbitrum internal txs
		// and we want to disallow BlobTxType since Arbitrum doesn't support EIP-4844 txs yet.
		return txQueueItem{}, types.ErrTxTypeNotSupported
	}

	if s.config().Timeboost.Enable && s.expressLaneService != nil {
		if !isExpressLaneController && s.expressLaneService.CurrentRoundHasController() {
			time.Sleep(s.config().Timeboost.ExpressLaneAdvantage)
		}
	}

	var blockStamp uint64
	if isExpressLaneController && config.Timeboost.QueueTimeoutInBlocks > 0 {
		blockStamp = s.execEngine.bc.CurrentBlock().Number.Uint64()
	}

	// The queues are no longer drained after the sequencer is stopped; reject
	// the tx instead of parking it.
	if s.Stopped() {
		return txQueueItem{}, ErrNoSequencer
	}
	queueItem := newRegularTxQueueItem(itemCtx, tx, options, resultChan, mode, isExpressLaneController, blockStamp)
	select {
	case s.txQueue <- queueItem:
	case <-enqueueCtx.Done():
		return txQueueItem{}, enqueueCtx.Err()
	case <-itemCtx.Done():
		return txQueueItem{}, itemCtx.Err()
	}
	return queueItem, nil
}

func (s *Sequencer) PreTxFilter(_ *params.ChainConfig, header *types.Header, statedb *state.StateDB, _ *arbosState.ArbosState, tx *types.Transaction, options *arbitrum_types.ConditionalOptions, sender common.Address, l1Info *arbos.L1Info, positionInBlock int) error {
	if s.nonceCache.Caching() {
		stateNonce := s.nonceCache.Get(header, statedb, sender)
		err := MakeNonceError(sender, tx.Nonce(), stateNonce)
		if err != nil {
			nonceCacheRejectedCounter.Inc(1)
			return err
		}
	}
	if options != nil {
		err := options.Check(l1Info.L1BlockNumber(), header.Time, statedb)
		if err != nil {
			conditionalTxRejectedBySequencerCounter.Inc(1)
			return err
		}
		conditionalTxAcceptedBySequencerCounter.Inc(1)
	}

	touchAddresses(statedb, tx, sender)
	if statedb.IsTxFiltered() {
		return state.ErrSeqFilter
	}

	addressFiltered, filteredAddresses := statedb.IsAddressFiltered()
	if addressFiltered {
		s.buildFilteredTxReport(tx, header, filteredAddresses, positionInBlock)
		return state.ErrSeqFilter
	}
	return nil
}

func (s *Sequencer) PostTxFilter(header *types.Header, statedb *state.StateDB, _ *arbosState.ArbosState, tx *types.Transaction, sender common.Address, dataGas uint64, result *core.ExecutionResult, positionInBlock int) error {
	if s.eventFilter != nil {
		logs := statedb.GetCurrentTxLogs()
		for _, l := range logs {
			for _, addr := range s.eventFilter.AddressesForFiltering(l.Topics, l.Data, l.Address) {
				statedb.TouchAddress(&addr)
			}
		}
	}
	if statedb.IsTxFiltered() {
		return state.ErrSeqFilter
	}
	if addressFiltered, filteredAddresses := statedb.IsAddressFiltered(); addressFiltered {
		s.buildFilteredTxReport(tx, header, filteredAddresses, positionInBlock)
		return state.ErrSeqFilter
	}

	// For redeems, skip nonce/revert-gas checks since those
	// don't apply to protocol-scheduled transactions.
	if tx.Type() == types.ArbitrumRetryTxType {
		return nil
	}

	if result.Err != nil && result.UsedGas > dataGas && result.UsedGas-dataGas <= s.config().MaxRevertGasReject {
		return arbitrum.NewRevertReason(result)
	}
	newNonce := statedb.GetNonce(sender)
	s.nonceCache.Update(header, sender, newNonce)
	newAddrAndNonce := addressAndNonce{sender, newNonce}
	nonceFailure, haveNonceFailure := s.nonceFailures.Take(newAddrAndNonce)
	if haveNonceFailure {
		// Immediately check if the transaction submission has been canceled
		err := nonceFailure.queueItem.ctx.Err()
		if err != nil {
			nonceFailure.queueItem.returnResult(err)
		} else if s.blockTxOrderer.IsSome() {
			// Hand this transaction (whose nonce is now correct) back to the orderer
			s.blockTxOrderer.Unwrap().OnNonceGapResolved(nonceFailure.queueItem)
		} else {
			s.txRetryQueue.Push(nonceFailure.queueItem)
		}
	}
	return nil
}

func (s *Sequencer) CheckHealth(ctx context.Context) error {
	forwarder := s.getForwarder()
	if forwarder != nil {
		return forwarder.CheckHealth(ctx)
	}
	if !s.IsActive() {
		return nil
	}
	if activeUntil := s.activeUntil.Load(); activeUntil != nil && time.Now().After(*activeUntil) {
		return ErrNotChosenSequencer
	}
	return nil
}

func (s *Sequencer) SetActiveUntil(deadline time.Time) {
	s.activeUntil.Store(&deadline)
}

func (s *Sequencer) ForwardTarget() string {
	s.forwarderMutex.Lock()
	defer s.forwarderMutex.Unlock()
	if s.forwarder == nil {
		return ""
	}
	return s.forwarder.PrimaryTarget()
}

func (s *Sequencer) ForwardTo(url string) error {
	err := s.setForwardTarget(url)
	s.resetFilteredTxWaitMetric()
	return err
}

func (s *Sequencer) setForwardTarget(url string) error {
	s.forwarderMutex.Lock()
	defer s.forwarderMutex.Unlock()
	if s.forwarder != nil {
		if s.forwarder.PrimaryTarget() == url {
			log.Warn("attempted to update sequencer forward target with existing target", "url", url)
			return nil
		}
		s.forwarder.Disable()
	}
	s.forwarder = NewForwarder([]string{url}, &s.config().Forwarder)
	err := s.forwarder.Initialize(s.GetContext())
	if err != nil {
		log.Error("failed to set forward agent", "err", err)
		s.forwarder = nil
	}
	s.isActive = false
	return err
}

func (s *Sequencer) Activate() {
	s.forwarderMutex.Lock()
	defer s.forwarderMutex.Unlock()
	if s.forwarder != nil {
		s.forwarder.Disable()
		s.forwarder = nil
	}
	if s.expressLaneService != nil {
		s.LaunchThread(func(context.Context) {
			// We launch redis sync (which is best effort) in parallel to avoid blocking sequencer activation
			s.expressLaneService.SyncFromRedis()
			time.Sleep(time.Second)
			s.expressLaneService.SyncFromRedis()
		})
	}
	s.isActive = true
}

func (s *Sequencer) Pause() {
	s.forwarderMutex.Lock()
	if s.forwarder != nil {
		s.forwarder.Disable()
		s.forwarder = nil
	}
	s.isActive = false
	s.forwarderMutex.Unlock()
	s.resetFilteredTxWaitMetric()
}

// resetFilteredTxWaitMetric zeroes filtered_tx_wait_seconds once this node stops sequencing.
// It first waits for any running StartSequencing call so that call can't overwrite the 0.
func (s *Sequencer) resetFilteredTxWaitMetric() {
	s.waitForInFlightSequencingTurn()
	delayedSequencerFilteredTxWaitSeconds.Update(0)
}

// waitForInFlightSequencingTurn returns once no sequencing turn is running. A caller that clears
// isActive first also stops the next turn, which re-reads the flag under this mutex.
func (s *Sequencer) waitForInFlightSequencingTurn() {
	s.createBlockMutex.Lock()
	defer s.createBlockMutex.Unlock()
}

const noSequencerErrorCode = -32010

type noSequencerError struct{}

func (noSequencerError) Error() string  { return "sequencer temporarily not available" }
func (noSequencerError) ErrorCode() int { return noSequencerErrorCode }

var ErrNoSequencer error = noSequencerError{}

// ErrNotChosenSequencer reports an active sequencer whose consensus lockout
// deadline has passed: it is no longer the chosen sequencer and commits would
// be rejected until the coordinator pauses it or it reacquires the lockout.
var ErrNotChosenSequencer = errors.New("sequencer is not the chosen sequencer")

func (s *Sequencer) getForwarder() *TxForwarder {
	s.forwarderMutex.Lock()
	defer s.forwarderMutex.Unlock()
	return s.forwarder
}

func (s *Sequencer) IsActive() bool {
	s.forwarderMutex.Lock()
	defer s.forwarderMutex.Unlock()
	return s.isActive
}

func (s *Sequencer) handleInactive(forwarder *TxForwarder, queueItems []txQueueItem) {
	if forwarder == nil {
		return
	}

	// Drain the parked nonce failures and forward them along with the queue items.
	for {
		failure, ok := s.nonceFailures.TakeOldest()
		if !ok {
			break
		}
		queueItems = append(queueItems, failure.queueItem)
	}

	publishResults := make(chan *txQueueItem, len(queueItems))
	for _, item := range queueItems {
		go func() {
			if s.forwardQueueItem(forwarder, item) {
				publishResults <- &item
			} else {
				publishResults <- nil
			}
		}()
	}
	for range queueItems {
		remainingItem := <-publishResults
		if remainingItem != nil {
			s.txRetryQueue.Push(*remainingItem)
		}
	}
}

// forwardQueueItem forwards a drained item, returning true if it should be re-queued for retry
// (the forwarder is temporarily disabled). Invalid items are dropped with their error.
func (s *Sequencer) forwardQueueItem(forwarder *TxForwarder, item txQueueItem) bool {
	// Skip abandoned submissions: the forwarder ignores the item ctx, so a
	// drained item whose submitter timed out would still be forwarded.
	if err := item.ctx.Err(); err != nil {
		item.returnResult(err)
		return false
	}
	var err error
	if item.isAuctionResolution {
		err = forwarder.PublishAuctionResolutionTransaction(item.ctx, item.tx)
	} else {
		err = forwarder.PublishTransaction(item.ctx, item.tx, item.options)
	}
	if errors.Is(err, ErrNoSequencer) {
		return true
	}
	if err != nil {
		log.Warn("failed to forward transaction", "txHash", item.tx.Hash(), "err", err)
	}
	item.returnResult(err)
	return false
}

var sequencerInternalError = errors.New("sequencer internal error")

func (s *Sequencer) expireNonceFailures() {
	defer nonceFailureCacheSizeGauge.Update(int64(s.nonceFailures.Len()))
	for {
		failure, ok := s.nonceFailures.TakeExpired()
		if !ok {
			return
		}
		// Check queueCtx status before notifying client
		queueItem := failure.queueItem
		err := queueItem.ctx.Err()
		if err != nil {
			// queueCtx has already timed out, return that error
			queueItem.returnResultMaybeLog(err, true)
		} else {
			// nonce-failure-cache-expiry timeout, return the original nonce error
			queueItem.returnResultMaybeLog(failure.nonceErr, true)
		}
	}
}

// There's no guarantee that returned tx nonces will be correct
func (s *Sequencer) precheckNonces(queueItems []txQueueItem, latestHeader *types.Header, latestState *state.StateDB) []txQueueItem {
	bc := s.execEngine.bc
	nextHeaderNumber := arbmath.BigAdd(latestHeader.Number, common.Big1)
	arbosVersion := types.DeserializeHeaderExtraInformation(latestHeader).ArbOSFormatVersion
	signer := types.MakeSigner(bc.Config(), nextHeaderNumber, latestHeader.Time, arbosVersion)
	outputQueueItems := make([]txQueueItem, 0, len(queueItems))
	pendingNonces := make(map[common.Address]uint64)
	for _, queueItem := range queueItems {
		tx := queueItem.tx
		sender, err := types.Sender(signer, tx)
		if err != nil {
			queueItem.returnResult(err)
			continue
		}
		stateNonce := latestState.GetNonce(sender)
		pendingNonce, pending := pendingNonces[sender]
		if !pending {
			pendingNonce = stateNonce
		}
		txNonce := tx.Nonce()
		if txNonce == pendingNonce {
			pendingNonces[sender] = txNonce + 1
			if txNonce > stateNonce {
				// The predecessor is in this batch, park the successor so PostTxFilter can revive it
				// the moment the predecessor lands
				s.nonceFailures.Add(NonceError{sender, txNonce, stateNonce}, queueItem)
				continue
			}
		} else if txNonce < stateNonce || txNonce > pendingNonce {
			// It's impossible for this tx to succeed so far,
			// because its nonce is lower than the state nonce
			// or higher than the highest tx nonce we've seen.
			err := MakeNonceError(sender, txNonce, stateNonce)
			if errors.Is(err, core.ErrNonceTooHigh) {
				var nonceError NonceError
				if !errors.As(err, &nonceError) {
					log.Warn("unreachable nonce error is not nonceError")
					continue
				}
				// Retry this transaction if its predecessor appears
				s.nonceFailures.Add(nonceError, queueItem)
				continue
			} else if err != nil {
				nonceCacheRejectedCounter.Inc(1)
				queueItem.returnResult(err)
				continue
			} else {
				log.Warn("unreachable nonce err == nil condition hit in precheckNonces")
			}
		}
		// If neither if condition was hit, then txNonce >= stateNonce && txNonce < pendingNonce
		// This tx might still go through if previous txs fail.
		// We'll include it in the output queue in case that happens.
		outputQueueItems = append(outputQueueItems, queueItem)
	}
	nonceFailureCacheSizeGauge.Update(int64(s.nonceFailures.Len()))
	return outputQueueItems
}

// drainQueueItems drains the queues in priority order (auction resolution, then retry, then
// submitted). The first two queues always drain fully; the submitted-tx queue only fills the
// room left under maxQueueItems. Safe for concurrent consumers: items taken by another consumer
// after the length snapshot are skipped, and concurrent pushes are left for the next drain.
func (s *Sequencer) drainQueueItems(maxQueueItems int) []txQueueItem {
	auctionResolutionLen := len(s.timeboostAuctionResolutionTxQueue)
	retryQueueLen := s.txRetryQueue.Len()
	capacityRemaining := max(maxQueueItems-(retryQueueLen+auctionResolutionLen), 0)
	pendingTxQueueLen := len(s.txQueue)
	txQueueLen := min(pendingTxQueueLen, capacityRemaining)
	if txQueueLen < pendingTxQueueLen {
		sequencerQueueThrottledCounter.Inc(int64(pendingTxQueueLen - txQueueLen))
	}
	capacity := auctionResolutionLen + retryQueueLen + txQueueLen
	queueItems := make([]txQueueItem, 0, capacity)
	for range auctionResolutionLen {
		select {
		case queueItem := <-s.timeboostAuctionResolutionTxQueue:
			log.Debug("Popped the auction resolution tx", "txHash", queueItem.tx.Hash())
			queueItems = append(queueItems, queueItem)
		default:
		}
	}
	for range retryQueueLen {
		queueItem := s.txRetryQueue.Pop()
		if queueItem.tx == nil {
			// Pop returned the zero value: another consumer emptied the queue.
			break
		}
		queueItems = append(queueItems, queueItem)
	}
	for range txQueueLen {
		select {
		case queueItem := <-s.txQueue:
			queueItems = append(queueItems, queueItem)
		default:
		}
	}
	return queueItems
}

// validateTimeboostExpiry returns the block-age expiry error for a timeboosted item, or nil.
func validateTimeboostExpiry(config *SequencerConfig, currentHeader *types.Header, queueItem txQueueItem) error {
	if !queueItem.isTimeboosted || queueItem.blockStamp == 0 ||
		currentHeader.Number.Uint64() < queueItem.blockStamp+config.Timeboost.QueueTimeoutInBlocks {
		return nil
	}
	err := fmt.Errorf("timeboosted tx: %s has hit block based timeout. currentBlockNum: %d, blockStamp: %d, blockExpiry: %d",
		queueItem.tx.Hash(),
		currentHeader.Number.Uint64()+1,
		queueItem.blockStamp,
		queueItem.blockStamp+config.Timeboost.QueueTimeoutInBlocks,
	)
	// The timeboost result isn't read by anyone, so we log the error
	log.Info("Error sequencing timeboost tx", "err", err)
	return err
}

// validateQueueItem returns the reason a drained item must be dropped (canceled item ctx,
// oversized tx, timeboost block-age expiry, fee cap below basefee), or nil to sequence it.
func validateQueueItem(config *SequencerConfig, currentHeader *types.Header, baseFee *big.Int, queueItem txQueueItem) error {
	if err := queueItem.ctx.Err(); err != nil {
		return err
	}
	if queueItem.txSize > config.MaxTxDataSize {
		return txpool.ErrOversizedData
	}
	if err := validateTimeboostExpiry(config, currentHeader, queueItem); err != nil {
		return err
	}
	if arbmath.BigLessThan(queueItem.tx.GasFeeCap(), baseFee) {
		return fmt.Errorf("%w: maxFeePerGas: %s baseFee: %s", core.ErrFeeCapTooLow, queueItem.tx.GasFeeCap(), baseFee)
	}
	return nil
}

// drainAndValidateQueueItems drains the queues and filters out the invalid items, returning the
// validation failure to each dropped item's submitter.
func (s *Sequencer) drainAndValidateQueueItems(config *SequencerConfig, currentHeader *types.Header, baseFee *big.Int, maxQueueItems int) []txQueueItem {
	unvalidatedItems := s.drainQueueItems(maxQueueItems)
	// Filter in place: unvalidatedItems is freshly allocated with no other reference.
	queueItems := unvalidatedItems[:0]
	for _, queueItem := range unvalidatedItems {
		if err := validateQueueItem(config, currentHeader, baseFee, queueItem); err != nil {
			queueItem.returnResult(err)
		} else {
			queueItems = append(queueItems, queueItem)
		}
	}
	return queueItems
}

func (s *Sequencer) drainValidatedTxs(latestHeader *types.Header, statedb *state.StateDB, baseFee *big.Int, maxQueueItems int) []txQueueItem {
	// This config snapshot can lag the block creator's if a hot reload lands in between, so the
	// drain may validate with different limits than the rest of the block; that's acceptable.
	queueItems := s.drainAndValidateQueueItems(s.config(), latestHeader, baseFee, maxQueueItems)
	if len(queueItems) == 0 {
		return nil
	}
	return s.precheckNonces(queueItems, latestHeader, statedb)
}

func readBaseFeeAndCollectTips(statedb *state.StateDB) (*big.Int, bool, error) {
	baseFee, err := arbosState.BaseFee(statedb)
	if err != nil {
		log.Error("failed to read the base fee from the latest state", "err", err)
		return nil, false, err
	}
	collectTips, err := arbosState.CollectTips(statedb)
	if err != nil {
		log.Error("failed to read the collect-tips flag from the latest state", "err", err)
		return nil, false, err
	}

	return baseFee, collectTips, nil
}

func (s *Sequencer) createBlockWithRegularTxs(ctx context.Context) (*execution.SequencedMsg, time.Duration) {
	config := s.config()
	latestHeader := s.execEngine.bc.CurrentBlock()
	statedb, err := s.execEngine.bc.StateAt(latestHeader.Root, latestHeader.Number, latestHeader.Time)
	if err != nil {
		log.Error("failed to get the latest state to sequence a block", "err", err)
		return nil, config.MaxBlockSpeed
	}
	baseFee, collectTips, err := readBaseFeeAndCollectTips(statedb)
	if err != nil {
		return nil, config.MaxBlockSpeed
	}

	ordererConfig := txOrdererConfig{
		latestHeader:         latestHeader,
		baseFee:              baseFee,
		maxBlockTxCandidates: config.MaxBlockTxCandidates,
		maxBlockSpeed:        config.MaxBlockSpeed,
		maxTxDataSize:        config.MaxTxDataSize,
	}
	var (
		strategy orderingStrategy
		orderer  txOrderer
	)
	if collectTips && !config.PGA.DangerousForceFIFO {
		strategy = orderingStrategyPGA
		orderer = NewPGATxOrderer(ctx, s, ordererConfig, config.PGA, s.execEngine.transactionBroadcaster)
		pgaOrderingCounter.Inc(1)
	} else {
		strategy = orderingStrategyFIFO
		orderer = newFIFOTxOrderer(s, ordererConfig, config.FIFO, config.PollInterval, s.dataLimitedBlockStreak)
		fifoOrderingCounter.Inc(1)
	}
	if s.orderingStrategy.Swap(strategy) != strategy {
		log.Info("Sequencer transaction ordering strategy", "strategy", strategy, "blockNumber", latestHeader.Number.Uint64()+1)
	}

	s.blockTxOrderer = containers.Some(orderer)
	defer func() {
		s.blockTxOrderer = containers.None[txOrderer]()
	}()

	sequencedMsg, throttle := s.createBlockWithTxOrderer(ctx, orderer, statedb)
	if s.pendingQueueItemsResults == nil {
		s.dataLimitedBlockStreak = 0
	}

	// For testing, record the throttle duration for this block hash so tests can assert on it.
	if s.blockThrottlesForTesting != nil {
		s.blockThrottlesForTesting[sequencedMsg.MsgResult.BlockHash] = throttle
	}

	return sequencedMsg, throttle
}

// createBlockWithTxOrderer creates one block from the txs yielded by the orderer; split from
// createBlockWithRegularTxs so tests can inject the orderer.
func (s *Sequencer) createBlockWithTxOrderer(ctx context.Context, orderer txOrderer, statedb *state.StateDB) (sequencedMsg *execution.SequencedMsg, throttleRegularSequencingFor time.Duration) {
	s.pendingQueueItemsResults = nil
	forwarder := s.getForwarder()

	var hooks *FullSequencingHooks
	config := s.config()

	// On exit, requeue whatever the orderer still holds; on a panic, fail the txs instead:
	// a requeue could resurrect a tx that panics the sequencer in a loop.
	defer func() {
		if panicErr := recover(); panicErr != nil {
			log.Error("sequencer block creation panicked", "panic", panicErr, "backtrace", string(debug.Stack()))
			// Return an internal error to any queue items we were trying to process
			items := orderer.TakeRemaining()
			if hooks != nil {
				for _, st := range hooks.sequencedTxs {
					items = append(items, st.queueItem)
				}
			}
			for _, item := range items {
				// This can race, but that's alright: returnResult drops a second terminal result.
				item.returnResult(sequencerInternalError)
			}
			s.pendingQueueItemsResults = nil
			// Wait for the MaxBlockSpeed until attempting to create a block again
			throttleRegularSequencingFor = config.MaxBlockSpeed
			return
		}
		for _, item := range orderer.TakeRemaining() {
			s.txRetryQueue.Push(item)
		}
	}()
	defer nonceFailureCacheSizeGauge.Update(int64(s.nonceFailures.Len()))

	if ctx.Err() != nil {
		// Context canceled; retry promptly.
		return nil, 0
	}

	if forwarder != nil {
		// We are forwarding (no longer the active sequencer); do not sequence locally.
		// backgroundForwarder drains and forwards the pending txs on its own thread.
		return nil, config.MaxBlockSpeed
	}

	// Reset the nonce cache before the nonce precheck inside the orderer's StartBlock drain.
	s.nonceCache.Resize(config.NonceCacheSize) // Would probably be better in a config hook but this is basically free
	s.nonceCache.BeginNewBlock()

	if !orderer.StartBlock(statedb) {
		return nil, orderer.BlockInterval()
	}

	hooks = MakeSequencingHooks(
		orderer,
		config.MaxTxDataSize,
		s,
		s.execEngine.transactionBroadcaster,
	)

	timestamp := time.Now().Unix()
	s.L1BlockAndTimeMutex.Lock()
	l1Block := s.l1BlockNumber.Load()
	l1Timestamp := s.l1Timestamp
	s.L1BlockAndTimeMutex.Unlock()

	if s.l1Reader != nil && (l1Block == 0 || math.Abs(float64(l1Timestamp)-float64(timestamp)) > config.MaxAcceptableTimestampDelta.Seconds()) {
		// #nosec G115
		log.Error(
			"cannot sequence: unknown L1 block or L1 timestamp too far from local clock time",
			"l1Block", l1Block,
			"l1Timestamp", time.Unix(int64(l1Timestamp), 0),
			"localTimestamp", time.Unix(timestamp, 0),
		)
		return nil, config.MaxBlockSpeed
	}

	header := &arbostypes.L1IncomingMessageHeader{
		Kind:        arbostypes.L1MessageType_L2Message,
		Poster:      l1pricing.BatchPosterAddress,
		BlockNumber: l1Block,
		Timestamp:   arbmath.SaturatingUCast[uint64](timestamp),
		RequestId:   nil,
		L1BaseFee:   nil,
	}

	s.pendingFilteredTxReports = nil

	start := time.Now()
	var (
		block *types.Block
		err   error
	)
	if config.EnableProfiling {
		sequencedMsg, block, err = s.execEngine.SequenceTransactionsWithProfiling(header, hooks)
	} else {
		sequencedMsg, block, err = s.execEngine.SequenceTransactions(header, hooks)
	}

	if len(s.pendingFilteredTxReports) > 0 && s.execEngine.filteringReportRPCClient != nil {
		reports := s.pendingFilteredTxReports
		s.LaunchThread(func(ctx context.Context) {
			if _, err := s.execEngine.filteringReportRPCClient.ReportFilteredTransactions(ReportProducerSequencer, reports).Await(ctx); err != nil {
				log.Error("failed to report filtered transactions", "count", len(reports), "err", err)
			}
		})
	}
	s.pendingFilteredTxReports = nil
	elapsed := time.Since(start)
	blockCreationTimer.Update(elapsed.Nanoseconds())
	if elapsed >= time.Second*5 {
		var blockNum *big.Int
		if block != nil {
			blockNum = block.Number()
		}
		log.Warn("took over 5 seconds to sequence a block", "elapsed", elapsed, "numTxes", len(hooks.sequencedTxs), "success", block != nil, "l2Block", blockNum)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			// thread closed. We'll later try to forward these messages.
			for _, st := range hooks.sequencedTxs {
				s.txRetryQueue.Push(st.queueItem)
			}
			return nil, config.MaxBlockSpeed // don't return failure to avoid retrying immediately
		}
		log.Error("error sequencing transactions", "err", err)
		for _, st := range hooks.sequencedTxs {
			st.queueItem.returnResult(err)
		}
		for _, queueItem := range orderer.TakeRemaining() {
			queueItem.returnResult(err)
		}
		return nil, 0
	}

	madeBlock := false
	for _, st := range hooks.sequencedTxs {
		if st.err == nil {
			madeBlock = true
		}
	}

	s.pendingQueueItemsResults = &pendingQueueItemsResults{
		block: block,
		hooks: hooks,
	}

	if madeBlock {
		return sequencedMsg, orderer.BlockInterval()
	}
	// Items were present but no block was produced (e.g. all txs failed this
	// round); retry promptly.
	return sequencedMsg, 0
}

func (s *Sequencer) EndSequencing(ctx context.Context, errWhileSequencing error) {
	s.createBlockMutex.Lock()
	defer s.createBlockMutex.Unlock()

	// The staged results are consumed on every path below; clearing them in one
	// place keeps a no-op turn's EndSequencing from re-processing stale results.
	defer func() { s.pendingQueueItemsResults = nil }()

	if s.pendingDelayedMsgCommit {
		s.pendingDelayedMsgCommit = false
		if errWhileSequencing == nil {
			// The block was durably written; remove the delayed message now.
			s.execEngine.popSequencedDelayedMessage()
		}
		// On error (e.g. ErrRetrySequencer) leave the message queued for retry.
		return
	}

	if s.pendingQueueItemsResults == nil {
		return
	}

	// The block is done, so retries below go straight to the retry queue.
	hooks := s.pendingQueueItemsResults.hooks

	dataLimitedBlock := false
	defer func() {
		if dataLimitedBlock {
			s.dataLimitedBlockStreak++
		} else {
			s.dataLimitedBlockStreak = 0
		}
	}()

	if errors.Is(errWhileSequencing, execution.ErrRetrySequencer) {
		// Requeue for the next attempt; if we are no longer the active sequencer, the next
		// backgroundForwarder tick forwards the retry queue, outside the createBlockMutex.
		for _, st := range hooks.sequencedTxs {
			s.txRetryQueue.Push(st.queueItem)
		}
		return
	}

	if errWhileSequencing != nil {
		for _, st := range hooks.sequencedTxs {
			st.queueItem.returnResult(errWhileSequencing)
		}
	} else {
		if s.pendingQueueItemsResults.block != nil {
			successfulBlocksCounter.Inc(1)
			s.nonceCache.Finalize(s.pendingQueueItemsResults.block)
		}

		madeBlock := false
		var blockTxSize int64
		blockOutOfGas := false
		for _, st := range hooks.sequencedTxs {
			queueItem := st.queueItem
			err := st.err
			if err == nil {
				madeBlock = true
				blockTxSize += int64(queueItem.txSize)
				txSizeHistogram.Update(int64(queueItem.txSize))
			}
			if errors.Is(err, core.ErrGasLimitReached) {
				// There's not enough gas left in the block for this tx.
				if madeBlock {
					blockOutOfGas = true
					// There was already an earlier tx in the block; retry in a fresh block.
					s.txRetryQueue.Push(queueItem)
					continue
				}
			}
			if errors.Is(err, core.ErrIntrinsicGas) {
				// Strip additional information, as it's incorrect due to L1 data gas.
				err = core.ErrIntrinsicGas
			}
			var nonceError NonceError
			if errors.As(err, &nonceError) && nonceError.txNonce > nonceError.stateNonce {
				s.nonceFailures.Add(nonceError, queueItem)
				continue
			}
			queueItem.returnResult(err)
		}

		if madeBlock {
			blockTxSizeHistogram.Update(blockTxSize)
			finishReason := s.pendingQueueItemsResults.hooks.ordererStatus
			dataLimitedBlock = finishReason == blockSizeLimitReached
			if dataLimitedBlock {
				dataLimitedBlocksCounter.Inc(1)
			} else if finishReason == blockGasLimitReached || blockOutOfGas {
				gasLimitedBlocksCounter.Inc(1)
			} else if finishReason == exhaustedQueue {
				txExhaustedBlocksCounter.Inc(1)
			} else if finishReason == blockTimeLimitReached {
				timeLimitedBlocksCounter.Inc(1)
			}
		}
	}
}

func (s *Sequencer) updateLatestParentChainBlock(header *types.Header) {
	s.L1BlockAndTimeMutex.Lock()
	defer s.L1BlockAndTimeMutex.Unlock()

	l1BlockNumber := arbutil.ParentHeaderToL1BlockNumber(header)
	if header.Time > s.l1Timestamp || (header.Time == s.l1Timestamp && l1BlockNumber > s.l1BlockNumber.Load()) {
		s.l1Timestamp = header.Time
		s.l1BlockNumber.Store(l1BlockNumber)
	}
}

func (s *Sequencer) Initialize(ctx context.Context) error {
	if s.l1Reader == nil {
		return nil
	}

	header, err := s.l1Reader.LastHeader(ctx)
	if err != nil {
		return err
	}
	s.updateLatestParentChainBlock(header)

	return nil
}

func (s *Sequencer) InitializeExpressLaneService(
	auctioneerAddr common.Address,
	roundTimingInfo *timeboost.RoundTimingInfo,
	expressLaneTracker *timeboost.ExpressLaneTracker,
) error {
	configFetcher := func() *timeboost.ExpressLaneServiceConfig {
		c := s.config()
		return &timeboost.ExpressLaneServiceConfig{
			QueueTimeout:                 c.QueueTimeout,
			MaxFutureSequenceDistance:    c.Timeboost.MaxFutureSequenceDistance,
			RedisUrl:                     c.Timeboost.RedisUrl,
			RedisUpdateEventsChannelSize: c.Timeboost.RedisUpdateEventsChannelSize,
		}
	}
	els, err := timeboost.NewExpressLaneService(
		s,
		configFetcher,
		roundTimingInfo,
		expressLaneTracker,
	)
	if err != nil {
		return fmt.Errorf("failed to create express lane service. err: %w", err)
	}
	s.auctioneerAddr = auctioneerAddr
	s.expressLaneService = els
	return nil
}

const maxConsecutiveExpectedSurplusFailures = 20

const delayedSequencingPanicThrottle = time.Minute

var (
	usableBytesInBlob    = big.NewInt(int64(len(kzg4844.Blob{}) * 31 / 32))
	blobTxBlobGasPerBlob = big.NewInt(params.BlobTxBlobGasPerBlob)
)

func (s *Sequencer) logExpectedSurplusError(err error) {
	s.expectedSurplusFailureCount++

	logLevel := log.Error
	if s.expectedSurplusFailureCount <= maxConsecutiveExpectedSurplusFailures {
		logLevel = log.Warn
	}

	logLevel("expected surplus soft/hard thresholds are enabled but unable to fetch latest expected surplus, retrying",
		"err", err,
		"consecutiveFailures", s.expectedSurplusFailureCount)
}

func (s *Sequencer) updateExpectedSurplus(ctx context.Context) (int64, error) {
	header, err := s.l1Reader.LastHeader(ctx)
	if err != nil {
		return 0, fmt.Errorf("error encountered getting latest header from l1reader while updating expectedSurplus: %w", err)
	}
	l1GasPrice := header.BaseFee.Int64()

	// The locally cached backlog now only feeds its gauge, not expectedSurplus.
	// #nosec G115
	cachedBacklogCallDataUnits := int64(s.execEngine.backlogCallDataUnits())

	// Use unitsSinceUpdate (not the cache) as the backlog term: it resets in the same
	// transition that debits the surplus, so the two terms stay aligned (no saw-tooth).
	surplus, unsettledUnits, err := s.execEngine.getL1PricingSurplusAndUnitsSinceUpdate()
	if err != nil {
		return 0, fmt.Errorf("error encountered getting l1 pricing surplus while updating expectedSurplus: %w", err)
	}
	// #nosec G115
	backlogCallDataUnits := int64(unsettledUnits)
	var backlogCost int64 // backlog units are already scaled by TxDataNonZeroGasEIP2028 = 16, so we divide them by 16 while calculating cost for blobs and for EIP7623 pricing accordingly
	switch s.config().ExpectedSurplusGasPriceMode {
	case "CalldataPrice":
		backlogCost = backlogCallDataUnits * header.BaseFee.Int64()
	case "BlobPrice":
		if s.config().Dangerous.DisableBlobBaseFeeCheck {
			if !s.expectedSurplusUpdated {
				// only print notification once
				log.Info("expected surplus calculation is set to use blob price but --execution.sequencer.dangerous.disable-blob-base-fee-check is set, falling back to calldata price model")
			}
			backlogCost = backlogCallDataUnits * header.BaseFee.Int64()
		} else if header.BlobGasUsed == nil || header.ExcessBlobGas == nil {
			if !s.expectedSurplusUpdated {
				// only print notification once
				log.Info("expected surplus calculation is set to use blob price but latest parent chain header has BlobGasUsed or ExcessBlobGas as nil, falling back to calldata price model")
			}
			backlogCost = backlogCallDataUnits * header.BaseFee.Int64()
		} else {
			blobFeePerByte, err := s.parentChain.BlobFeePerByte(ctx, header)
			if err != nil {
				return 0, fmt.Errorf("error encountered getting blob base fee while updating expectedSurplus: %w", err)
			}

			// We want to calculate the following two values:
			// - l1GasPrice = (blobFeePerByte * blobTxBlobGasPerBlob) / (usableBytesInBlob * 16)
			// - backlogCost = backlogCallDataUnits * (blobFeePerByte * blobTxBlobGasPerBlob) / (usableBytesInBlob * 16)
			// If we divide by usableBytesInBlob too early, the value of blobFeePerByte becomes zero because of rounding.
			// Then even if we multiply with backlogCallDataUnits, the value will still remain zero.
			// This is why we multiply with backlogCallDataUnits before we divide.
			if backlogCallDataUnits == 0 {
				blobFeePerByte.Mul(blobFeePerByte, blobTxBlobGasPerBlob)
				blobFeePerByte.Div(blobFeePerByte, usableBytesInBlob)
				l1GasPrice = blobFeePerByte.Int64() / 16
				backlogCost = 0
			} else {
				// l1GasPrice can be zero because of roundings, hence backlogCost is calculated separately
				backlogFee := big.NewInt(backlogCallDataUnits)
				backlogFee.Mul(backlogFee, blobFeePerByte)
				backlogFee.Mul(backlogFee, blobTxBlobGasPerBlob)
				backlogFee.Div(backlogFee, usableBytesInBlob)
				backlogCost = backlogFee.Int64() / 16
				l1GasPrice = backlogCost / backlogCallDataUnits
			}
		}
	case "CalldataPrice7623":
		l1GasPrice = (header.BaseFee.Int64() * 40) / 16
		backlogCost = (backlogCallDataUnits * header.BaseFee.Int64() * 40) / 16
	default:
		return 0, fmt.Errorf("unrecognized ExpectedSurplusGasPriceMode: %s", s.config().ExpectedSurplusGasPriceMode)
	}

	expectedSurplus := surplus - backlogCost

	// update metrics
	l1GasPriceGauge.Update(l1GasPrice)
	callDataUnitsBacklogGauge.Update(cachedBacklogCallDataUnits)
	currentSurplusGauge.Update(surplus)
	expectedSurplusGauge.Update(expectedSurplus)
	config := s.config()
	if config.ExpectedSurplusSoftThreshold != "default" && expectedSurplus < int64(config.expectedSurplusSoftThreshold) {
		log.Warn("expected surplus is below soft threshold", "value", expectedSurplus, "threshold", config.expectedSurplusSoftThreshold)
	}
	s.expectedSurplusFailureCount = 0
	return expectedSurplus, nil
}

func (s *Sequencer) StartExpressLaneService(ctx context.Context) {
	if s.expressLaneService != nil {
		s.expressLaneService.Start(ctx)
	}
}

func (s *Sequencer) backgroundForwarder(_ context.Context) time.Duration {
	config := s.config()
	txQueueLen := int64(len(s.txQueue))
	sequencerQueueGauge.Update(txQueueLen)
	sequencerQueueHistogram.Update(txQueueLen)

	forwarder := s.getForwarder()
	if forwarder != nil {
		queueItems := s.drainQueueItems(math.MaxInt)
		s.handleInactive(forwarder, queueItems)
	} else {
		// StartSequencing turns are not guaranteed (paused without a forwarder,
		// or sequencing yielding while exec catches up); expire here so parked
		// nonce-gap txs get their prompt nonce error instead of waiting out the
		// queue-timeout abort.
		s.nonceFailures.Resize(config.NonceFailureCacheSize)
		s.expireNonceFailures()
	}
	return config.PollInterval
}

func (s *Sequencer) Start(ctxIn context.Context) error {
	s.StopWaiter.Start(ctxIn, s)

	config := s.config()
	if (config.ExpectedSurplusHardThreshold != "default" || config.ExpectedSurplusSoftThreshold != "default") && s.l1Reader == nil {
		return errors.New("expected surplus soft/hard thresholds are enabled but l1Reader is nil")
	}

	if s.l1Reader != nil {
		initialBlockNr := s.l1BlockNumber.Load()
		if initialBlockNr == 0 {
			return errors.New("sequencer not initialized")
		}

		expectedSurplus, err := s.updateExpectedSurplus(ctxIn)
		if err != nil {
			if config.ExpectedSurplusHardThreshold != "default" {
				return fmt.Errorf("expected-surplus-hard-threshold is enabled but error fetching initial expected surplus value: %w", err)
			}
			log.Error("expected-surplus-soft-threshold is enabled but error fetching initial expected surplus value", "err", err)
		} else {
			s.expectedSurplus = expectedSurplus
			s.expectedSurplusUpdated = true
		}
		s.CallIteratively(func(ctx context.Context) time.Duration {
			expectedSurplus, err := s.updateExpectedSurplus(ctxIn)
			s.expectedSurplusMutex.Lock()
			defer s.expectedSurplusMutex.Unlock()
			if err != nil {
				s.expectedSurplusUpdated = false
				s.logExpectedSurplusError(err)
				return 0
			}
			s.expectedSurplusUpdated = true
			s.expectedSurplus = expectedSurplus
			return 5 * time.Second
		})

		headerChan, cancel := s.l1Reader.Subscribe(false)

		s.LaunchThread(func(ctx context.Context) {
			defer cancel()
			for {
				select {
				case header, ok := <-headerChan:
					if !ok {
						return
					}
					s.updateLatestParentChainBlock(header)
				case <-ctx.Done():
					return
				}
			}
		})
	}

	s.CallIteratively(s.backgroundForwarder)

	s.startFilterSetReporting()

	return nil
}

func (s *Sequencer) reportFilterSetIDs(ctx context.Context, rpcClient *FilteringReportRPCClient) error {
	service := s.addressFilterService.Load()
	if service == nil {
		log.Debug("skipping filter-set ids report: address-filter service not configured")
		return nil
	}
	if !service.AllFilesLoaded() {
		// When address filtering is set, the node blocks on the initial S3
		// hash-list downloads during initialization (AddressFilterService.Initialize),
		// so a running sequencer should always have every filter-set id loaded.
		return errors.New("not all filter-set ids loaded yet")
	}
	filterSetIDs := service.CurrentFilterSetIDs()
	_, err := rpcClient.ReportCurrentFilterSetIDs(&addressfilter.FilterSetIDsReport{
		FilterSetIDs: filterSetIDs,
		ChainID:      s.execEngine.ChainID().Uint64(),
		ReportedAt:   time.Now().UTC(),
	}).Await(ctx)
	return err
}

func (s *Sequencer) startFilterSetReporting() {
	rpcClient := s.execEngine.GetFilteringReportRPCClient()
	if rpcClient == nil {
		return
	}
	if s.addressFilterService.Load() == nil {
		log.Warn("filtering report RPC client is configured but address filtering is not")
	}
	interval := s.config().FilterSetReportingInterval
	s.CallIteratively(func(ctx context.Context) time.Duration {
		if !s.IsActive() {
			return interval
		}
		if err := s.reportFilterSetIDs(ctx, rpcClient); err != nil {
			log.Warn("failed to report current filter-set ids", "err", err)
		}
		return interval
	})
}

// NonceFailureCount returns the number of nonce-too-high transactions parked for their predecessor.
func (s *Sequencer) NonceFailureCount() int {
	return s.nonceFailures.Len()
}

// QueuedTxCount returns the length of the incoming tx queue. It excludes the retry queue, parked
// nonce failures, and the auction resolution queue.
func (s *Sequencer) QueuedTxCount() int {
	return len(s.txQueue)
}

// WaitForSequencingPassForTesting blocks until any in-flight sequencing turn has finished, so a
// test can assert on what that turn did. Tests do not need it after Pause, which waits already.
func (s *Sequencer) WaitForSequencingPassForTesting() {
	s.waitForInFlightSequencingTurn()
}

func (s *Sequencer) OrderingStrategyForTesting() string {
	return s.orderingStrategy.Load().String()
}

// RecordBlockThrottlesForTesting makes the sequencer record the throttle it chooses after each
// produced block, read back through BlockThrottleForTesting.
func (s *Sequencer) RecordBlockThrottlesForTesting() {
	s.createBlockMutex.Lock()
	defer s.createBlockMutex.Unlock()
	s.blockThrottlesForTesting = make(map[common.Hash]time.Duration)
}

// TakeBlockThrottlesForTesting returns the recorded throttles and stops recording.
func (s *Sequencer) TakeBlockThrottlesForTesting() map[common.Hash]time.Duration {
	s.createBlockMutex.Lock()
	defer s.createBlockMutex.Unlock()
	throttles := s.blockThrottlesForTesting
	s.blockThrottlesForTesting = nil
	return throttles
}

func (s *Sequencer) hasPendingRegularTxs() bool {
	return s.txRetryQueue.Len() > 0 ||
		len(s.txQueue) > 0 ||
		len(s.timeboostAuctionResolutionTxQueue) > 0
}

// DigestMessage ensures the engine call doesn't race with sequencing.
func (s *Sequencer) DigestMessage(msgIdx arbutil.MessageIndex, msg *arbostypes.MessageWithMetadata, msgForPrefetch *arbostypes.MessageWithMetadata) (*execution.MessageResult, error) {
	s.createBlockMutex.Lock()
	defer s.createBlockMutex.Unlock()
	return s.execEngine.DigestMessage(msgIdx, msg, msgForPrefetch)
}

// Reorg ensures the engine call doesn't race with sequencing.
func (s *Sequencer) Reorg(msgIdxOfFirstMsgToAdd arbutil.MessageIndex, newMessages []arbostypes.MessageWithMetadataAndBlockInfo) ([]*execution.MessageResult, error) {
	s.createBlockMutex.Lock()
	defer s.createBlockMutex.Unlock()
	return s.execEngine.Reorg(msgIdxOfFirstMsgToAdd, newMessages)
}

// ResequenceReorgedMessage ensures the engine call doesn't race with sequencing.
func (s *Sequencer) ResequenceReorgedMessage(msg *arbostypes.MessageWithMetadata) (*execution.SequencedMsg, error) {
	s.createBlockMutex.Lock()
	defer s.createBlockMutex.Unlock()
	return s.execEngine.ResequenceReorgedMessage(msg)
}

// AppendLastSequencedBlock ensures the engine call doesn't race with sequencing.
func (s *Sequencer) AppendLastSequencedBlock() error {
	s.createBlockMutex.Lock()
	defer s.createBlockMutex.Unlock()
	return s.execEngine.AppendLastSequencedBlock()
}

func (s *Sequencer) StartSequencing(ctx context.Context) (*execution.SequencedMsg, time.Duration) {
	// Held for the whole turn so Pause can wait out one already running.
	s.createBlockMutex.Lock()
	defer s.createBlockMutex.Unlock()

	s.pendingDelayedMsgCommit = false
	config := s.config()

	// Service the nonceFailures cache every turn, regardless of which turn is
	// taken (or none), so stuck entries are expired even when there are no other
	// pending regular txs.
	s.nonceFailures.Resize(config.NonceFailureCacheSize)
	s.expireNonceFailures()

	if !s.IsActive() {
		return nil, min(config.PollInterval, config.MaxBlockSpeed)
	}
	s.execEngine.updateFilteredTxWaitMetric()

	now := time.Now()
	turn, wait := decideSequencingTurn(
		s.sequencingState,
		s.hasPendingRegularTxs(),
		s.execEngine.hasPendingDelayedMsgs(),
		now,
		min(config.PollInterval, config.MaxBlockSpeed),
	)
	switch turn {
	case regularSequencingTurn:
		sequencedMsg, throttleRegularSequencingFor := s.createBlockWithRegularTxs(ctx)
		s.sequencingState = sequencingStateAfterRegularSequencing(s.sequencingState, throttleRegularSequencingFor, now)
		return sequencedMsg, 0
	case delayedSequencingTurn:
		sequencedMsg, throttleDelayedSequencingFor := s.sequenceDelayedMessage(config)
		s.pendingDelayedMsgCommit = sequencedMsg != nil
		s.sequencingState = sequencingStateAfterDelayedSequencing(s.sequencingState, throttleDelayedSequencingFor, now)
		return sequencedMsg, 0
	default:
		return nil, wait
	}
}

func (s *Sequencer) sequenceDelayedMessage(config *SequencerConfig) (sequencedMsg *execution.SequencedMsg, throttleDelayedSequencingFor time.Duration) {
	defer func() {
		if panicErr := recover(); panicErr != nil {
			log.Error("delayed message sequencing panicked", "panic", panicErr, "backtrace", string(debug.Stack()))
			throttleDelayedSequencingFor = delayedSequencingPanicThrottle
		}
	}()
	sequencedMsg, err := s.execEngine.SequenceDelayedMessage()
	if err != nil || sequencedMsg == nil {
		return nil, config.MaxBlockSpeed
	}
	return sequencedMsg, 0
}

func (s *Sequencer) StopAndWait() {
	// expressLaneService is started by ExecutionNode via StartExpressLaneService,
	// but stopped here because the Sequencer owns it.
	if s.config().Timeboost.Enable && s.expressLaneService != nil {
		s.expressLaneService.StopAndWait()
	}
	s.StopWaiter.StopAndWait()
	if s.txRetryQueue.Len() == 0 &&
		len(s.txQueue) == 0 &&
		s.nonceFailures.Len() == 0 &&
		len(s.timeboostAuctionResolutionTxQueue) == 0 {
		return
	}
	// this usually means that coordinator's safe-shutdown-delay is too low
	log.Warn("Sequencer has queued items while shutting down",
		"txQueue", len(s.txQueue),
		"retryQueue", s.txRetryQueue.Len(),
		"nonceFailures", s.nonceFailures.Len(),
		"timeboostAuctionResolutionTxQueue", len(s.timeboostAuctionResolutionTxQueue))
	forwarder := s.getForwarder()
	if forwarder == nil {
		return
	}
	// Bound the whole drain: a hung forwarding target must not hang shutdown.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The existing forwarder runs on the sequencer's StopWaiter context, which
	// was canceled above, so its publishes would fail immediately. Create a
	// fresh forwarder on the shutdown context for the final drain.
	forwarder = NewForwarder(forwarder.targets, &s.config().Forwarder)
	if err := forwarder.Initialize(shutdownCtx); err != nil {
		log.Error("failed to initialize the shutdown forwarder; failing the queued transactions", "err", err)
		s.failQueuedItems()
		return
	}
	defer forwarder.StopAndWait()
	// Drain in a loop: txs may be enqueued while a batch is being forwarded.
	for shutdownCtx.Err() == nil {
		queueItems := s.drainQueueItems(math.MaxInt)
		if len(queueItems) == 0 && s.nonceFailures.Len() == 0 {
			return
		}
		s.handleInactive(forwarder, queueItems)
	}
	log.Error("gave up draining the queues while shutting down; some transactions were not forwarded",
		"txQueue", len(s.txQueue),
		"retryQueue", s.txRetryQueue.Len(),
		"nonceFailures", s.nonceFailures.Len(),
		"timeboostAuctionResolutionTxQueue", len(s.timeboostAuctionResolutionTxQueue))
}

// failQueuedItems resolves every queued tx and parked nonce failure with ErrNoSequencer so
// submitters fail fast instead of waiting out their abort deadlines.
func (s *Sequencer) failQueuedItems() {
	for _, item := range s.drainQueueItems(math.MaxInt) {
		item.returnResult(ErrNoSequencer)
	}
	for {
		failure, ok := s.nonceFailures.TakeOldest()
		if !ok {
			return
		}
		failure.queueItem.returnResult(ErrNoSequencer)
	}
}

func (s *Sequencer) MakeSameBlockSequencingHooksAndHeaderForTest(_ *testing.T, txes types.Transactions) (*arbostypes.L1IncomingMessageHeader, *FullSequencingHooks) {
	hooks := MakeZeroTxSizeSequencingHooksForTesting(txes, s, nil)

	s.L1BlockAndTimeMutex.Lock()
	l1Block := s.l1BlockNumber.Load()
	s.L1BlockAndTimeMutex.Unlock()

	header := &arbostypes.L1IncomingMessageHeader{
		Kind:        arbostypes.L1MessageType_L2Message,
		Poster:      l1pricing.BatchPosterAddress,
		BlockNumber: l1Block,
		Timestamp:   arbmath.SaturatingUCast[uint64](time.Now().Unix()),
	}

	s.pendingFilteredTxReports = nil

	return header, hooks
}

func (s *Sequencer) DispatchPendingFilteredTxReportsForTest(_ *testing.T) {
	if len(s.pendingFilteredTxReports) > 0 && s.execEngine.filteringReportRPCClient != nil {
		reports := s.pendingFilteredTxReports
		s.LaunchThread(func(ctx context.Context) {
			if _, err := s.execEngine.filteringReportRPCClient.ReportFilteredTransactions(ReportProducerSequencer, reports).Await(ctx); err != nil {
				log.Error("failed to report filtered transactions", "count", len(reports), "err", err)
			}
		})
	}
	s.pendingFilteredTxReports = nil
}

func (s *Sequencer) SetAddressFilterServiceForTest(_ *testing.T, service *addressfilter.FilterService) {
	s.addressFilterService.Store(service)
}
