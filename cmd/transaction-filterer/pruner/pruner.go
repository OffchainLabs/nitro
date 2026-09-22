// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package pruner

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/spf13/pflag"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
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

type ParentChainConfig struct {
	Connection rpcclient.ClientConfig `koanf:"connection"`
	Bridge     string                 `koanf:"bridge"`
}

type Config struct {
	Enable               bool              `koanf:"enable"`
	ParentChain          ParentChainConfig `koanf:"parent-chain"`
	StartDelayedMsgIdx   uint64            `koanf:"start-delayed-msg-idx"`
	StartParentBlock     uint64            `koanf:"start-parent-block"`
	PollInterval         time.Duration     `koanf:"poll-interval"`
	ParentBlockChunkSize uint64            `koanf:"parent-block-chunk-size"`
}

var DefaultConfig = Config{
	Enable: false,
	ParentChain: ParentChainConfig{
		Connection: rpcclient.DefaultClientConfig,
	},
	PollInterval:         time.Minute,
	ParentBlockChunkSize: 1000,
}

func (c *Config) Validate() error {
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

func ParentChainConfigAddOptions(prefix string, f *pflag.FlagSet) {
	rpcclient.RPCClientAddOptions(prefix+".connection", f, &DefaultConfig.ParentChain.Connection)
	f.String(prefix+".bridge", DefaultConfig.ParentChain.Bridge, "parent chain bridge contract address (hex); required when pruning is enabled")
}

func ConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".enable", DefaultConfig.Enable, "enable background pruning of entries from the on-chain filter set once the corresponding delayed messages are sequenced")
	ParentChainConfigAddOptions(prefix+".parent-chain", f)
	f.Uint64(prefix+".start-delayed-msg-idx", DefaultConfig.StartDelayedMsgIdx, "delayed message index from which the pruner starts processing")
	f.Uint64(prefix+".start-parent-block", DefaultConfig.StartParentBlock, "parent chain block from which the pruner starts scanning")
	f.Duration(prefix+".poll-interval", DefaultConfig.PollInterval, "interval between parent chain scans")
	f.Uint64(prefix+".parent-block-chunk-size", DefaultConfig.ParentBlockChunkSize, "max parent chain block range per LookupMessagesInRange call")
}

type Options struct {
	config            Config
	chainId           *big.Int
	parentChainClient *ethclient.Client
	childChainClient  *ethclient.Client
	delayedBridge     *arbnode.DelayedBridge
	manager           *precompilesgen.ArbFilteredTransactionsManager
}

func NewOptions(
	cfg Config,
	chainId *big.Int,
	parentChainClient, childChainClient *ethclient.Client,
	delayedBridge *arbnode.DelayedBridge,
) (*Options, error) {
	if !cfg.Enable {
		return &Options{config: cfg}, nil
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
	manager, err := precompilesgen.NewArbFilteredTransactionsManager(types.ArbFilteredTransactionsManagerAddress, childChainClient)
	if err != nil {
		return nil, err
	}
	return &Options{
		config:            cfg,
		chainId:           chainId,
		parentChainClient: parentChainClient,
		childChainClient:  childChainClient,
		delayedBridge:     delayedBridge,
		manager:           manager,
	}, nil
}

// Setup starts a parent-chain RPC client, constructs the delayed bridge, and returns a Pruner
// plus a cleanup func that closes the parent-chain client. Returns a disabled Pruner when cfg.Enable is false.
func Setup(
	ctx context.Context,
	cfg Config,
	chainId int64,
	childChainClient *ethclient.Client,
	unfilterQueue chan<- common.Hash,
) (*Pruner, func(), error) {
	noop := func() {}
	if !cfg.Enable {
		return &Pruner{}, noop, nil
	}
	if !common.IsHexAddress(cfg.ParentChain.Bridge) {
		return nil, noop, fmt.Errorf("pruning.parent-chain.bridge is required and must be a valid hex address; got %q", cfg.ParentChain.Bridge)
	}
	addr := common.HexToAddress(cfg.ParentChain.Bridge)
	if addr == (common.Address{}) {
		return nil, noop, errors.New("pruning.parent-chain.bridge must not be the zero address")
	}
	parentChainRPCClient := rpcclient.NewRpcClient(func() *rpcclient.ClientConfig { return &cfg.ParentChain.Connection }, nil)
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
	opts, err := NewOptions(cfg, big.NewInt(chainId), parentChainClient, childChainClient, delayedBridge)
	if err != nil {
		cleanup()
		return nil, noop, err
	}
	return New(opts, unfilterQueue), cleanup, nil
}

type Pruner struct {
	stopwaiter.StopWaiter

	config            Config
	chainId           *big.Int
	parentChainClient *ethclient.Client
	childChainClient  *ethclient.Client
	delayedBridge     *arbnode.DelayedBridge
	manager           *precompilesgen.ArbFilteredTransactionsManager
	unfilterQueue     chan<- common.Hash

	nextParentBlock   uint64
	nextDelayedMsgIdx uint64
}

func New(opts *Options, unfilterQueue chan<- common.Hash) *Pruner {
	if opts == nil || !opts.config.Enable {
		return &Pruner{}
	}
	return &Pruner{
		config:            opts.config,
		chainId:           opts.chainId,
		parentChainClient: opts.parentChainClient,
		childChainClient:  opts.childChainClient,
		delayedBridge:     opts.delayedBridge,
		manager:           opts.manager,
		unfilterQueue:     unfilterQueue,
		nextParentBlock:   opts.config.StartParentBlock,
		nextDelayedMsgIdx: opts.config.StartDelayedMsgIdx,
	}
}

func (p *Pruner) Start(ctx context.Context) {
	if !p.config.Enable {
		return
	}
	p.StopWaiter.Start(ctx, p)
	if p.config.StartParentBlock == 0 && p.config.StartDelayedMsgIdx == 0 {
		log.Info("pruner scanning from genesis; set pruning.start-parent-block and pruning.start-delayed-msg-idx to avoid rescan on each restart")
	}
	p.CallIteratively(p.tick)
}

func (p *Pruner) StopAndWait() {
	if !p.config.Enable {
		return
	}
	p.StopWaiter.StopAndWait()
}

func (p *Pruner) tick(ctx context.Context) time.Duration {
	if err := p.scanAndEnqueueUnfilters(ctx); err != nil {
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

func delayedTxHashes(msg *arbostypes.L1IncomingMessage, chainId *big.Int) ([]common.Hash, error) {
	// Skip internal kinds: no user-filterable txs.
	if isInternalDelayedMsgKind(msg.Header.Kind) {
		return nil, nil
	}
	txs, buildBlockOnError, err := arbos.ParseL2Transactions(msg, chainId, params.MaxDebugArbosVersionSupported)
	if err != nil {
		if !buildBlockOnError {
			return nil, err
		}
		log.Warn("error parsing incoming delayed message, sequencer produced an empty block", "kind", msg.Header.Kind, "err", err)
		return nil, nil
	}
	hashes := make([]common.Hash, 0, len(txs))
	for _, tx := range txs {
		hashes = append(hashes, tx.Hash())
	}
	return hashes, nil
}

type msgGroup struct {
	DelayedMsgIdx          uint64
	DelayedTxHashes        []common.Hash
	ParentChainBlockNumber uint64
}

type scanResult struct {
	Groups                 []msgGroup
	LastScannedParentBlock uint64
	Stopped                bool
	StopParentBlock        uint64
}

// scan never advances pruner state; the caller advances per group on processing success.
func (p *Pruner) scan(ctx context.Context) (*scanResult, error) {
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

	res := &scanResult{LastScannedParentBlock: toBlock}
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
		hashes, err := delayedTxHashes(msg.Message, p.chainId)
		if err != nil {
			log.Error("error parsing incoming delayed message", "delayedMsgIdx", delayedMsgIdx, "kind", msg.Message.Header.Kind, "err", err)
			res.Stopped = true
			res.StopParentBlock = msg.ParentChainBlockNumber
			return res, nil
		}
		res.Groups = append(res.Groups, msgGroup{
			DelayedMsgIdx:          delayedMsgIdx,
			DelayedTxHashes:        hashes,
			ParentChainBlockNumber: msg.ParentChainBlockNumber,
		})
		expectedNextMsgIdx = delayedMsgIdx + 1
	}
	return res, nil
}

// scanAndEnqueueUnfilters advances per-group on success; nextParentBlock advances only after every group, so a failure mid-chunk retries cleanly.
func (p *Pruner) scanAndEnqueueUnfilters(ctx context.Context) error {
	res, err := p.scan(ctx)
	if err != nil {
		return err
	}
	if res == nil {
		return nil
	}
	for _, g := range res.Groups {
		if !p.processGroup(ctx, g) {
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

// processGroup reports whether every hash in g already reads unfiltered; the caller must not advance past g otherwise.
// Enqueued and failed hashes are re-checked next tick, which is the only retry an unfilter gets.
func (p *Pruner) processGroup(ctx context.Context, g msgGroup) bool {
	callOpts := &bind.CallOpts{Context: ctx}
	done := true
	for _, h := range g.DelayedTxHashes {
		filtered, err := p.manager.IsTransactionFiltered(callOpts, h)
		if err != nil {
			log.Warn("IsTransactionFiltered check failed", "txHash", h.Hex(), "err", err)
			return false
		}
		if !filtered {
			continue
		}
		select {
		case p.unfilterQueue <- h:
			log.Info("enqueued unfilter", "txHash", h.Hex())
			done = false
		case <-ctx.Done():
			return false
		}
	}
	return done
}
