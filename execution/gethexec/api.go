// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/arbitrum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/retryables"
	"github.com/offchainlabs/nitro/execution"
	"github.com/offchainlabs/nitro/timeboost"
	"github.com/offchainlabs/nitro/util/arbmath"
)

type ArbAPI struct {
	txPublisher              TransactionPublisher
	bulkBlockMetadataFetcher *BulkBlockMetadataFetcher
	execEngine               *ExecutionEngine
}

func NewArbAPI(publisher TransactionPublisher, bulkBlockMetadataFetcher *BulkBlockMetadataFetcher, execEngine *ExecutionEngine) *ArbAPI {
	return &ArbAPI{
		txPublisher:              publisher,
		bulkBlockMetadataFetcher: bulkBlockMetadataFetcher,
		execEngine:               execEngine,
	}
}

type NumberAndBlockMetadata struct {
	BlockNumber uint64        `json:"blockNumber"`
	RawMetadata hexutil.Bytes `json:"rawMetadata"`
}

func (a *ArbAPI) MaintenanceStatus(ctx context.Context) execution.MaintenanceStatus {
	return *a.execEngine.MaintenanceStatus()
}

// CheckPublisherHealth returns an error if the transaction publisher of the node, such as
// its sequencer or its transaction forwarder, is not healthy.
func (a *ArbAPI) CheckPublisherHealth(ctx context.Context) error {
	return a.txPublisher.CheckHealth(ctx)
}

// GetRawBlockMetadata returns the block number and the raw block metadata of each block
// in the range from fromBlock to toBlock that has metadata. It returns an error if the
// node does not serve block metadata, if fromBlock is greater than toBlock, or if the
// range exceeds the configured block limit.
func (a *ArbAPI) GetRawBlockMetadata(ctx context.Context, fromBlock, toBlock rpc.BlockNumber) ([]NumberAndBlockMetadata, error) {
	if a.bulkBlockMetadataFetcher == nil {
		return nil, errors.New("arb_getRawBlockMetadata is not available")
	}
	return a.bulkBlockMetadataFetcher.Fetch(ctx, fromBlock, toBlock)
}

type ArbTimeboostAuctioneerAPI struct {
	txPublisher TransactionPublisher
}

func NewArbTimeboostAuctioneerAPI(publisher TransactionPublisher) *ArbTimeboostAuctioneerAPI {
	return &ArbTimeboostAuctioneerAPI{publisher}
}

func (a *ArbTimeboostAuctioneerAPI) SubmitAuctionResolutionTransaction(ctx context.Context, tx *types.Transaction) error {
	return a.txPublisher.PublishAuctionResolutionTransaction(ctx, tx)
}

type ArbTimeboostAPI struct {
	txPublisher TransactionPublisher
}

func NewArbTimeboostAPI(publisher TransactionPublisher) *ArbTimeboostAPI {
	return &ArbTimeboostAPI{publisher}
}

// SendExpressLaneTransaction submits a signed transaction to the sequencer through the
// express lane for the given auction round. It returns an error if the submission is
// missing, malformed or rejected by the sequencer.
func (a *ArbTimeboostAPI) SendExpressLaneTransaction(ctx context.Context, msg *timeboost.JsonExpressLaneSubmission) error {
	if msg == nil {
		return errors.New("missing required parameter")
	}
	goMsg, err := timeboost.JsonSubmissionToGo(msg)
	if err != nil {
		return err
	}
	if err := a.txPublisher.PublishExpressLaneTransaction(ctx, goMsg); err != nil {
		return err
	}
	sender, _ := types.Sender(types.LatestSignerForChainID(goMsg.ChainId), goMsg.Transaction)
	log.Info("Submitted express lane transaction", "hash", goMsg.Transaction.Hash().Hex(), "from", sender, "nonce", goMsg.Transaction.Nonce(), "round", goMsg.Round, "sequenceNumber", goMsg.SequenceNumber)
	return nil
}

type ArbDebugAPI struct {
	blockchain        *core.BlockChain
	blockRangeBound   uint64
	timeoutQueueBound uint64
}

func NewArbDebugAPI(blockchain *core.BlockChain, blockRangeBound uint64, timeoutQueueBound uint64) *ArbDebugAPI {
	return &ArbDebugAPI{blockchain, blockRangeBound, timeoutQueueBound}
}

type PricingModelHistory struct {
	Start            uint64     `json:"start"`
	End              uint64     `json:"end"`
	Step             uint64     `json:"step"`
	Timestamp        []uint64   `json:"timestamp"`
	BaseFee          []*big.Int `json:"baseFee"`
	GasBacklog       []uint64   `json:"gasBacklog"`
	GasUsed          []uint64   `json:"gasUsed"`
	MinBaseFee       *big.Int   `json:"minBaseFee"`
	SpeedLimit       uint64     `json:"speedLimit"`
	PerBlockGasLimit uint64     `json:"perBlockGasLimit"`
	PerTxGasLimit    uint64     `json:"perTxGasLimit"`
	PricingInertia   uint64     `json:"pricingInertia"`
	BacklogTolerance uint64     `json:"backlogTolerance"`

	L1BaseFeeEstimate      []*big.Int `json:"l1BaseFeeEstimate"`
	L1LastSurplus          []*big.Int `json:"l1LastSurplus"`
	L1FundsDue             []*big.Int `json:"l1FundsDue"`
	L1FundsDueForRewards   []*big.Int `json:"l1FundsDueForRewards"`
	L1UnitsSinceUpdate     []uint64   `json:"l1UnitsSinceUpdate"`
	L1LastUpdateTime       []uint64   `json:"l1LastUpdateTime"`
	L1EquilibrationUnits   *big.Int   `json:"l1EquilibrationUnits"`
	L1PerBatchCost         int64      `json:"l1PerBatchCost"`
	L1AmortizedCostCapBips uint64     `json:"l1AmortizedCostCapBips"`
	L1PricingInertia       uint64     `json:"l1PricingInertia"`
	L1PerUnitReward        uint64     `json:"l1PerUnitReward"`
	L1PayRewardTo          string     `json:"l1PayRewardTo"`
}

func (api *ArbDebugAPI) evenlySpaceBlocks(start, end rpc.BlockNumber) (uint64, uint64, uint64, uint64, error) {
	start, _ = api.blockchain.ClipToPostNitroGenesis(start)
	end, _ = api.blockchain.ClipToPostNitroGenesis(end)

	blocks := end.Int64() - start.Int64() + 1
	// #nosec G115
	bound := int64(api.blockRangeBound)
	step := int64(1)
	if blocks > bound {
		step = int64(float64(blocks)/float64(bound) + 0.5)
		blocks = arbmath.MinInt(bound, blocks/step)
	}
	if blocks <= 0 {
		return 0, 0, 0, 0, fmt.Errorf("invalid block range: %v to %v", start.Int64(), end.Int64())
	}

	// #nosec G115
	first := uint64(end.Int64() - step*(blocks-1)) // minus 1 to include the fact that we start from the last
	// #nosec G115
	return first, uint64(step), uint64(end), uint64(blocks), nil
}

// PricingModel returns the parent chain and child chain pricing state at evenly spaced
// blocks between start and end, with at most the configured block range bound of samples.
// Per-block values are arrays, one entry per sample; the pricing parameters are read at the
// last sample.
func (api *ArbDebugAPI) PricingModel(ctx context.Context, start, end rpc.BlockNumber) (PricingModelHistory, error) {

	first, step, last, blocks, err := api.evenlySpaceBlocks(start, end)
	if err != nil {
		return PricingModelHistory{}, err
	}

	history := PricingModelHistory{
		Start:                first,
		End:                  last,
		Step:                 step,
		Timestamp:            make([]uint64, blocks),
		BaseFee:              make([]*big.Int, blocks),
		GasBacklog:           make([]uint64, blocks),
		GasUsed:              make([]uint64, blocks),
		L1BaseFeeEstimate:    make([]*big.Int, blocks),
		L1LastSurplus:        make([]*big.Int, blocks),
		L1FundsDue:           make([]*big.Int, blocks),
		L1FundsDueForRewards: make([]*big.Int, blocks),
		L1UnitsSinceUpdate:   make([]uint64, blocks),
		L1LastUpdateTime:     make([]uint64, blocks),
	}

	for i := uint64(0); i < blocks; i++ {
		state, header, err := stateAndHeader(api.blockchain, first+i*step)
		if err != nil {
			return history, err
		}
		l1Pricing := state.L1PricingState()
		l2Pricing := state.L2PricingState()

		history.Timestamp[i] = header.Time
		history.BaseFee[i] = header.BaseFee

		gasBacklog, _ := l2Pricing.GasBacklog()
		l1BaseFeeEstimate, _ := l1Pricing.PricePerUnit()
		l1FundsDue, _ := l1Pricing.BatchPosterTable().TotalFundsDue()
		l1FundsDueForRewards, _ := l1Pricing.FundsDueForRewards()
		l1UnitsSinceUpdate, _ := l1Pricing.UnitsSinceUpdate()
		l1LastUpdateTime, _ := l1Pricing.LastUpdateTime()
		l1LastSurplus, _ := l1Pricing.LastSurplus()

		history.GasBacklog[i] = gasBacklog
		history.GasUsed[i] = header.GasUsed

		history.L1BaseFeeEstimate[i] = l1BaseFeeEstimate
		history.L1FundsDue[i] = l1FundsDue
		history.L1FundsDueForRewards[i] = l1FundsDueForRewards
		history.L1UnitsSinceUpdate[i] = l1UnitsSinceUpdate
		history.L1LastUpdateTime[i] = l1LastUpdateTime
		history.L1LastSurplus[i] = l1LastSurplus

		if i == uint64(blocks)-1 {
			speedLimit, _ := l2Pricing.SpeedLimitPerSecond()
			perBlockGasLimit, _ := l2Pricing.PerBlockGasLimit()
			perTxGasLimit, _ := l2Pricing.PerTxGasLimit()
			minBaseFee, _ := l2Pricing.MinBaseFeeWei()
			pricingInertia, _ := l2Pricing.PricingInertia()
			backlogTolerance, _ := l2Pricing.BacklogTolerance()

			l1PricingInertia, _ := l1Pricing.Inertia()
			l1EquilibrationUnits, _ := l1Pricing.EquilibrationUnits()
			l1PerBatchCost, _ := l1Pricing.PerBatchGasCost()
			l1AmortizedCostCapBips, _ := l1Pricing.AmortizedCostCapBips()
			l1PerUnitReward, _ := l1Pricing.PerUnitReward()
			l1PayRewardsTo, err := l1Pricing.PayRewardsTo()

			if err != nil {
				return history, err
			}
			history.MinBaseFee = minBaseFee
			history.SpeedLimit = speedLimit
			history.PerBlockGasLimit = perBlockGasLimit
			history.PerTxGasLimit = perTxGasLimit
			history.PricingInertia = pricingInertia
			history.BacklogTolerance = backlogTolerance
			history.L1PricingInertia = l1PricingInertia
			history.L1EquilibrationUnits = l1EquilibrationUnits
			history.L1PerBatchCost = l1PerBatchCost
			history.L1AmortizedCostCapBips = l1AmortizedCostCapBips
			history.L1PerUnitReward = l1PerUnitReward
			history.L1PayRewardTo = l1PayRewardsTo.Hex()
		}
	}
	return history, nil
}

type TimeoutQueueHistory struct {
	Start uint64   `json:"start"`
	End   uint64   `json:"end"`
	Step  uint64   `json:"step"`
	Count []uint64 `json:"count"`
}

// TimeoutQueueHistory returns the size of the retryable timeout queue at evenly spaced
// blocks between start and end, with at most the configured block range bound of samples.
func (api *ArbDebugAPI) TimeoutQueueHistory(ctx context.Context, start, end rpc.BlockNumber) (TimeoutQueueHistory, error) {
	first, step, last, blocks, err := api.evenlySpaceBlocks(start, end)
	if err != nil {
		return TimeoutQueueHistory{}, err
	}

	history := TimeoutQueueHistory{
		Start: first,
		End:   last,
		Step:  step,
		Count: make([]uint64, blocks),
	}

	for i := uint64(0); i < blocks; i++ {
		state, _, err := stateAndHeader(api.blockchain, first+i*step)
		if err != nil {
			return history, err
		}
		size, err := state.RetryableState().TimeoutQueue.Size()
		if err != nil {
			return history, err
		}
		history.Count[i] = size
	}
	return history, nil
}

type TimeoutQueue struct {
	BlockNumber uint64        `json:"blockNumber"`
	Tickets     []common.Hash `json:"tickets"`
	Timeouts    []uint64      `json:"timeouts"`
}

// TimeoutQueue returns the retryable tickets in the timeout queue at the given block, with
// the timeout of each queue entry in Unix seconds, or 0 if the retryable no longer exists.
// It returns at most one entry more than the configured timeout queue bound.
func (api *ArbDebugAPI) TimeoutQueue(ctx context.Context, blockNum rpc.BlockNumber) (TimeoutQueue, error) {

	blockNum, _ = api.blockchain.ClipToPostNitroGenesis(blockNum)

	queue := TimeoutQueue{
		// #nosec G115
		BlockNumber: uint64(blockNum),
		Tickets:     []common.Hash{},
		Timeouts:    []uint64{},
	}

	// #nosec G115
	state, _, err := stateAndHeader(api.blockchain, uint64(blockNum))
	if err != nil {
		return queue, err
	}

	closure := func(index uint64, ticket common.Hash) (bool, error) {

		// we don't care if the retryable has expired
		retryable, err := state.RetryableState().OpenRetryable(ticket, 0)
		if err != nil {
			return false, err
		}
		if retryable == nil {
			queue.Tickets = append(queue.Tickets, ticket)
			queue.Timeouts = append(queue.Timeouts, 0)
			return false, nil
		}
		timeout, err := retryable.CalculateTimeout()
		if err != nil {
			return false, err
		}
		windows, err := retryable.TimeoutWindowsLeft()
		if err != nil {
			return false, err
		}
		timeout -= windows * retryables.RetryableLifetimeSeconds

		queue.Tickets = append(queue.Tickets, ticket)
		queue.Timeouts = append(queue.Timeouts, timeout)
		return index == api.timeoutQueueBound, nil
	}

	err = state.RetryableState().TimeoutQueue.ForEach(closure)
	return queue, err
}

func stateAndHeader(blockchain *core.BlockChain, block uint64) (*arbosState.ArbosState, *types.Header, error) {
	header := blockchain.GetHeaderByNumber(block)
	if !blockchain.Config().IsArbitrumNitro(header.Number) {
		return nil, nil, types.ErrUseFallback
	}
	statedb, err := blockchain.StateAt(header.Root, header.Number, header.Time)
	if err != nil {
		return nil, nil, err
	}
	state, err := arbosState.OpenSystemArbosState(statedb, nil, true)
	return state, header, err
}

type ArbTraceForwarderAPI struct {
	fallbackClientUrl     string
	fallbackClientTimeout time.Duration
	blockchainConfig      *params.ChainConfig

	initialized    atomic.Bool
	mutex          sync.Mutex
	fallbackClient types.FallbackClient
}

func NewArbTraceForwarderAPI(blockchainConfig *params.ChainConfig, fallbackClientUrl string, fallbackClientTimeout time.Duration) *ArbTraceForwarderAPI {
	return &ArbTraceForwarderAPI{
		blockchainConfig:      blockchainConfig,
		fallbackClientUrl:     fallbackClientUrl,
		fallbackClientTimeout: fallbackClientTimeout,
	}
}

func (api *ArbTraceForwarderAPI) getFallbackClient() (types.FallbackClient, error) {
	if api.initialized.Load() {
		return api.fallbackClient, nil
	}
	api.mutex.Lock()
	defer api.mutex.Unlock()
	if api.initialized.Load() {
		return api.fallbackClient, nil
	}
	fallbackClient, err := arbitrum.CreateFallbackClient(api.fallbackClientUrl, api.fallbackClientTimeout, false)
	if err != nil {
		return nil, err
	}
	api.fallbackClient = fallbackClient
	api.initialized.Store(true)
	return api.fallbackClient, nil
}

func (api *ArbTraceForwarderAPI) forward(ctx context.Context, method string, args ...interface{}) (*json.RawMessage, error) {
	fallbackClient, err := api.getFallbackClient()
	if err != nil {
		return nil, err
	}
	if fallbackClient == nil {
		return nil, errors.New("arbtrace calls forwarding not configured") // TODO(magic)
	}
	var resp *json.RawMessage
	err = fallbackClient.CallContext(ctx, &resp, method, args...)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (api *ArbTraceForwarderAPI) blockSupportedByClassicNode(blockNumOrHash json.RawMessage) error {
	var bnh rpc.BlockNumberOrHash
	err := bnh.UnmarshalJSON(blockNumOrHash)
	if err != nil {
		return err
	}
	blockNum, isNum := bnh.Number()
	if !isNum {
		return nil
	}
	// #nosec G115
	if blockNum < 0 || blockNum > rpc.BlockNumber(api.blockchainConfig.ArbitrumChainParams.GenesisBlockNum) {
		return fmt.Errorf("block number %v is not supported by classic node", blockNum)
	}
	return nil
}

func (api *ArbTraceForwarderAPI) Call(ctx context.Context, callArgs json.RawMessage, traceTypes json.RawMessage, blockNumOrHash json.RawMessage) (*json.RawMessage, error) {
	err := api.blockSupportedByClassicNode(blockNumOrHash)
	if err != nil {
		return nil, err
	}
	return api.forward(ctx, "arbtrace_call", callArgs, traceTypes, blockNumOrHash)
}

func (api *ArbTraceForwarderAPI) CallMany(ctx context.Context, calls json.RawMessage, blockNumOrHash json.RawMessage) (*json.RawMessage, error) {
	err := api.blockSupportedByClassicNode(blockNumOrHash)
	if err != nil {
		return nil, err
	}
	return api.forward(ctx, "arbtrace_callMany", calls, blockNumOrHash)
}

func (api *ArbTraceForwarderAPI) ReplayBlockTransactions(ctx context.Context, blockNumOrHash json.RawMessage, traceTypes json.RawMessage) (*json.RawMessage, error) {
	err := api.blockSupportedByClassicNode(blockNumOrHash)
	if err != nil {
		return nil, err
	}
	return api.forward(ctx, "arbtrace_replayBlockTransactions", blockNumOrHash, traceTypes)
}

func (api *ArbTraceForwarderAPI) ReplayTransaction(ctx context.Context, txHash json.RawMessage, traceTypes json.RawMessage) (*json.RawMessage, error) {
	return api.forward(ctx, "arbtrace_replayTransaction", txHash, traceTypes)
}

func (api *ArbTraceForwarderAPI) Transaction(ctx context.Context, txHash json.RawMessage) (*json.RawMessage, error) {
	return api.forward(ctx, "arbtrace_transaction", txHash)
}

func (api *ArbTraceForwarderAPI) Get(ctx context.Context, txHash json.RawMessage, path json.RawMessage) (*json.RawMessage, error) {
	return api.forward(ctx, "arbtrace_get", txHash, path)
}

func (api *ArbTraceForwarderAPI) Block(ctx context.Context, blockNumOrHash json.RawMessage) (*json.RawMessage, error) {
	err := api.blockSupportedByClassicNode(blockNumOrHash)
	if err != nil {
		return nil, err
	}
	return api.forward(ctx, "arbtrace_block", blockNumOrHash)
}

func (api *ArbTraceForwarderAPI) Filter(ctx context.Context, filter json.RawMessage) (*json.RawMessage, error) {
	return api.forward(ctx, "arbtrace_filter", filter)
}
