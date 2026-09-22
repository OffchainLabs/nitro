// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package api

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync/atomic"
	"time"

	"github.com/spf13/pflag"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbos"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/util/rpcclient"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

type PruneConfig struct {
	Enable               bool          `koanf:"enable"`
	StartDelayedMsgIdx   uint64        `koanf:"start-delayed-msg-idx"`
	StartParentBlock     uint64        `koanf:"start-parent-block"`
	PollInterval         time.Duration `koanf:"poll-interval"`
	ParentBlockChunkSize uint64        `koanf:"parent-block-chunk-size"`
}

var DefaultPruneConfig = PruneConfig{
	Enable:               false,
	PollInterval:         time.Minute,
	ParentBlockChunkSize: 1000,
}

func (c *PruneConfig) Validate() error {
	if !c.Enable {
		return nil
	}
	if c.PollInterval <= 0 {
		return errors.New("pruning.poll-interval must be positive")
	}
	if c.ParentBlockChunkSize == 0 {
		return errors.New("pruning.parent-block-chunk-size must be positive")
	}
	// Either both start fields are zero (genesis) or both must be set; mixing yields permanent gap-stall.
	if (c.StartParentBlock == 0) != (c.StartDelayedMsgIdx == 0) {
		return errors.New("pruning.start-parent-block and pruning.start-delayed-msg-idx must both be zero or both non-zero")
	}
	return nil
}

func PruneConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".enable", DefaultPruneConfig.Enable, "enable background pruning of entries from the on-chain filter set once the corresponding delayed messages are sequenced")
	f.Uint64(prefix+".start-delayed-msg-idx", DefaultPruneConfig.StartDelayedMsgIdx, "delayed message index from which the pruner starts processing")
	f.Uint64(prefix+".start-parent-block", DefaultPruneConfig.StartParentBlock, "parent chain block from which the pruner starts scanning")
	f.Duration(prefix+".poll-interval", DefaultPruneConfig.PollInterval, "interval between parent chain scans")
	f.Uint64(prefix+".parent-block-chunk-size", DefaultPruneConfig.ParentBlockChunkSize, "max parent chain block range per LookupMessagesInRange call")
}

type PruneOptions struct {
	config            PruneConfig
	chainId           *big.Int
	parentChainClient *ethclient.Client
	childChainClient  *ethclient.Client
	delayedBridge     *arbnode.DelayedBridge
}

func NewPruneOptions(
	cfg PruneConfig,
	chainId *big.Int,
	parentChainClient, childChainClient *ethclient.Client,
	delayedBridge *arbnode.DelayedBridge,
) (*PruneOptions, error) {
	if !cfg.Enable {
		return &PruneOptions{config: cfg}, nil
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if chainId == nil {
		return nil, errors.New("pruning enabled but chain ID not provided")
	}
	if parentChainClient == nil {
		return nil, errors.New("pruning enabled but parent chain client not provided")
	}
	if childChainClient == nil {
		return nil, errors.New("pruning enabled but child chain client not provided")
	}
	if delayedBridge == nil {
		return nil, errors.New("pruning enabled but delayed bridge not provided")
	}
	return &PruneOptions{
		config:            cfg,
		chainId:           chainId,
		parentChainClient: parentChainClient,
		childChainClient:  childChainClient,
		delayedBridge:     delayedBridge,
	}, nil
}

// SetupPruning starts a parent-chain RPC client, constructs the delayed bridge, and returns
// validated PruneOptions plus a cleanup func that closes the parent-chain client. Returns
// (nil, no-op, nil) when cfg.Enable is false.
func SetupPruning(
	ctx context.Context,
	cfg PruneConfig,
	chainId int64,
	parentChainConn rpcclient.ClientConfig,
	bridgeAddr string,
	sequencerClient *ethclient.Client,
) (*PruneOptions, func(), error) {
	noop := func() {}
	if !cfg.Enable {
		return nil, noop, nil
	}
	if !common.IsHexAddress(bridgeAddr) {
		return nil, noop, fmt.Errorf("parent-chain.bridge is required and must be a valid hex address; got %q", bridgeAddr)
	}
	addr := common.HexToAddress(bridgeAddr)
	if addr == (common.Address{}) {
		return nil, noop, errors.New("parent-chain.bridge must not be the zero address")
	}
	parentChainRPCClient := rpcclient.NewRpcClient(func() *rpcclient.ClientConfig { return &parentChainConn }, nil)
	if err := parentChainRPCClient.Start(ctx); err != nil {
		return nil, noop, fmt.Errorf("starting parent chain rpc client: %w", err)
	}
	parentChainClient := ethclient.NewClient(parentChainRPCClient)
	cleanup := func() {
		parentChainClient.Close()
		parentChainRPCClient.Close()
	}
	delayedBridge, err := arbnode.NewDelayedBridge(parentChainClient, addr, 0)
	if err != nil {
		cleanup()
		return nil, noop, fmt.Errorf("creating delayed bridge: %w", err)
	}
	opts, err := NewPruneOptions(cfg, big.NewInt(chainId), parentChainClient, sequencerClient, delayedBridge)
	if err != nil {
		cleanup()
		return nil, noop, err
	}
	return opts, cleanup, nil
}

type pruner struct {
	stopwaiter.StopWaiter

	config            PruneConfig
	chainId           *big.Int
	parentChainClient *ethclient.Client
	childChainClient  *ethclient.Client
	delayedBridge     *arbnode.DelayedBridge
	manager           *atomic.Pointer[precompilesgen.ArbFilteredTransactionsManager]
	unfilterQueue     chan<- common.Hash

	nextParentBlock   uint64
	nextDelayedMsgIdx uint64
}

func newPruner(
	opts *PruneOptions,
	manager *atomic.Pointer[precompilesgen.ArbFilteredTransactionsManager],
	unfilterQueue chan<- common.Hash,
) *pruner {
	if opts == nil || !opts.config.Enable {
		return &pruner{}
	}
	return &pruner{
		config:            opts.config,
		chainId:           opts.chainId,
		parentChainClient: opts.parentChainClient,
		childChainClient:  opts.childChainClient,
		delayedBridge:     opts.delayedBridge,
		manager:           manager,
		unfilterQueue:     unfilterQueue,
		nextParentBlock:   opts.config.StartParentBlock,
		nextDelayedMsgIdx: opts.config.StartDelayedMsgIdx,
	}
}

func (p *pruner) Start(ctx context.Context) {
	if !p.config.Enable {
		return
	}
	p.StopWaiter.Start(ctx, p)
	if p.config.StartParentBlock == 0 && p.config.StartDelayedMsgIdx == 0 {
		log.Info("pruner scanning from genesis; set pruning.start-parent-block and pruning.start-delayed-msg-idx to avoid rescan on each restart")
	}
	p.CallIteratively(p.tick)
}

func (p *pruner) StopAndWait() {
	if !p.config.Enable {
		return
	}
	p.StopWaiter.StopAndWait()
}

func (p *pruner) tick(ctx context.Context) time.Duration {
	manager := p.manager.Load()
	if manager == nil {
		log.Info("pruner: sequencer client not set yet; skipping tick")
		return p.config.PollInterval
	}
	if err := p.scanAndEnqueueUnfilters(ctx, manager); err != nil {
		log.Warn("pruner tick failed", "err", err)
	}
	return p.config.PollInterval
}

func canProcessDelayedMsg(delayedMsgIdx, sequencedDelayedCount uint64) bool {
	return delayedMsgIdx < sequencedDelayedCount
}

func isInternalDelayedMsgKind(kind uint8) bool {
	switch kind {
	case arbostypes.L1MessageType_Initialize,
		arbostypes.L1MessageType_BatchPostingReport,
		arbostypes.L1MessageType_BatchForGasEstimation,
		arbostypes.L1MessageType_Invalid:
		return true
	}
	return false
}

type msgGroup struct {
	DelayedMsgIdx          uint64
	DelayedTxHashes        []common.Hash
	ParentChainBlockNumber uint64
}

type scanResult struct {
	Groups                 []msgGroup
	FinalizedChildNumber   *big.Int
	LastScannedParentBlock uint64
	Stopped                bool
	StopParentBlock        uint64
}

// scan never advances pruner state; the caller advances per group on processing success.
func (p *pruner) scan(ctx context.Context) (*scanResult, error) {
	finalizedChild, err := p.childChainClient.HeaderByNumber(ctx, big.NewInt(rpc.FinalizedBlockNumber.Int64()))
	if err != nil {
		return nil, fmt.Errorf("child chain finalized header: %w", err)
	}
	// L2 block header Nonce holds the cumulative count of delayed messages sequenced up to and including this block.
	sequencedDelayedCount := finalizedChild.Nonce.Uint64()
	if !canProcessDelayedMsg(p.nextDelayedMsgIdx, sequencedDelayedCount) {
		return nil, nil
	}

	finalizedParent, err := p.parentChainClient.HeaderByNumber(ctx, big.NewInt(rpc.FinalizedBlockNumber.Int64()))
	if err != nil {
		return nil, fmt.Errorf("parent chain finalized header: %w", err)
	}
	finalizedParentNum := finalizedParent.Number.Uint64()
	if p.nextParentBlock > finalizedParentNum {
		return nil, nil
	}

	toBlock := min(p.nextParentBlock+p.config.ParentBlockChunkSize-1, finalizedParentNum)
	msgs, err := p.delayedBridge.LookupMessagesInRange(
		ctx,
		new(big.Int).SetUint64(p.nextParentBlock),
		new(big.Int).SetUint64(toBlock),
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("lookup delayed messages: %w", err)
	}

	res := &scanResult{
		FinalizedChildNumber:   finalizedChild.Number,
		LastScannedParentBlock: toBlock,
	}
	expectedNextMsgIdx := p.nextDelayedMsgIdx
	for _, msg := range msgs {
		delayedMsgIdx, err := msg.Message.Header.SeqNum()
		if err != nil {
			log.Error("delayed message missing or invalid requestId", "err", err, "parentBlock", msg.ParentChainBlockNumber)
			res.Stopped = true
			res.StopParentBlock = msg.ParentChainBlockNumber
			return res, nil
		}
		if delayedMsgIdx < p.nextDelayedMsgIdx {
			continue
		}
		// Bridge emits contiguously; a gap means Start{ParentBlock,DelayedMsgIdx} are misaligned. Stop and surface.
		if delayedMsgIdx != expectedNextMsgIdx {
			log.Error("delayed message index gap", "expected", expectedNextMsgIdx, "got", delayedMsgIdx, "parentBlock", msg.ParentChainBlockNumber)
			res.Stopped = true
			res.StopParentBlock = msg.ParentChainBlockNumber
			return res, nil
		}
		if !canProcessDelayedMsg(delayedMsgIdx, sequencedDelayedCount) {
			res.Stopped = true
			res.StopParentBlock = msg.ParentChainBlockNumber
			return res, nil
		}
		var delayedTxHashes []common.Hash
		// Skip internal kinds: no user-filterable txs.
		if !isInternalDelayedMsgKind(msg.Message.Header.Kind) {
			txs, _, err := arbos.ParseL2Transactions(msg.Message, p.chainId, params.MaxDebugArbosVersionSupported)
			if err != nil {
				log.Error("error parsing incoming delayed message", "delayedMsgIdx", delayedMsgIdx, "kind", msg.Message.Header.Kind, "err", err)
				res.Stopped = true
				res.StopParentBlock = msg.ParentChainBlockNumber
				return res, nil
			}
			for _, tx := range txs {
				delayedTxHashes = append(delayedTxHashes, tx.Hash())
			}
		}
		res.Groups = append(res.Groups, msgGroup{
			DelayedMsgIdx:          delayedMsgIdx,
			DelayedTxHashes:        delayedTxHashes,
			ParentChainBlockNumber: msg.ParentChainBlockNumber,
		})
		expectedNextMsgIdx = delayedMsgIdx + 1
	}
	return res, nil
}

// scanAndEnqueueUnfilters advances per-group on success; nextParentBlock advances only after every group, so a failure mid-chunk retries cleanly.
func (p *pruner) scanAndEnqueueUnfilters(ctx context.Context, manager *precompilesgen.ArbFilteredTransactionsManager) error {
	res, err := p.scan(ctx)
	if err != nil {
		return err
	}
	if res == nil {
		return nil
	}
	callOpts := &bind.CallOpts{
		Context:     ctx,
		BlockNumber: res.FinalizedChildNumber,
	}
	for _, g := range res.Groups {
		if !p.processGroup(ctx, manager, callOpts, g) {
			return nil
		}
		p.nextDelayedMsgIdx = g.DelayedMsgIdx + 1
	}
	if res.Stopped {
		p.nextParentBlock = res.StopParentBlock
	} else {
		p.nextParentBlock = res.LastScannedParentBlock + 1
	}
	return nil
}

// processGroup returns false on ctx cancellation; the caller must not advance state past g.
func (p *pruner) processGroup(
	ctx context.Context,
	manager *precompilesgen.ArbFilteredTransactionsManager,
	callOpts *bind.CallOpts,
	g msgGroup,
) bool {
	for _, h := range g.DelayedTxHashes {
		filtered, err := manager.IsTransactionFiltered(callOpts, h)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return false
			}
			// Fail-open: check is a gas optimization; DeleteFilteredTransaction is idempotent on-chain.
			log.Warn("IsTransactionFiltered check failed; enqueueing unfilter optimistically", "txHash", h.Hex(), "err", err)
		} else if !filtered {
			continue
		}
		select {
		case p.unfilterQueue <- h:
			log.Info("enqueued unfilter", "txHash", h.Hex())
		case <-ctx.Done():
			return false
		}
	}
	return true
}
