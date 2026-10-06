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

type ChildChainConfig struct {
	Connection rpcclient.ClientConfig `koanf:"connection"`
}

type Config struct {
	Enable               bool              `koanf:"enable"`
	ParentChain          ParentChainConfig `koanf:"parent-chain"`
	ChildChain           ChildChainConfig  `koanf:"child-chain"`
	StartParentBlock     uint64            `koanf:"start-parent-block"`
	PollInterval         time.Duration     `koanf:"poll-interval"`
	ParentBlockChunkSize uint64            `koanf:"parent-block-chunk-size"`
}

var DefaultConfig = Config{
	Enable: false,
	ParentChain: ParentChainConfig{
		Connection: defaultConnection,
	},
	ChildChain: ChildChainConfig{
		Connection: defaultConnection,
	},
	PollInterval:         time.Minute,
	ParentBlockChunkSize: 1000,
}

// defaultConnection drops the "self-auth" default: the pruner runs without a local stack.
var defaultConnection = func() rpcclient.ClientConfig {
	c := rpcclient.DefaultClientConfig
	c.URL = ""
	return c
}()

func validateConnection(flag string, c *rpcclient.ClientConfig) error {
	switch c.URL {
	case "", "self", "self-auth":
		return fmt.Errorf("%s.url must be an external endpoint; got %q", flag, c.URL)
	}
	if err := c.Validate(); err != nil {
		return fmt.Errorf("%s: %w", flag, err)
	}
	return nil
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
	if !common.IsHexAddress(c.ParentChain.Bridge) || common.HexToAddress(c.ParentChain.Bridge) == (common.Address{}) {
		return fmt.Errorf("pruning.parent-chain.bridge must be a non-zero hex address; got %q", c.ParentChain.Bridge)
	}
	if err := validateConnection("pruning.parent-chain.connection", &c.ParentChain.Connection); err != nil {
		return err
	}
	return validateConnection("pruning.child-chain.connection", &c.ChildChain.Connection)
}

func ParentChainConfigAddOptions(prefix string, f *pflag.FlagSet) {
	rpcclient.RPCClientAddOptions(prefix+".connection", f, &DefaultConfig.ParentChain.Connection)
	f.String(prefix+".bridge", DefaultConfig.ParentChain.Bridge, "parent chain bridge contract address (hex); required when pruning is enabled")
}

func ChildChainConfigAddOptions(prefix string, f *pflag.FlagSet) {
	rpcclient.RPCClientAddOptions(prefix+".connection", f, &DefaultConfig.ChildChain.Connection)
}

func ConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".enable", DefaultConfig.Enable, "enable background pruning of entries from the on-chain filter set once the corresponding delayed messages are sequenced")
	ParentChainConfigAddOptions(prefix+".parent-chain", f)
	ChildChainConfigAddOptions(prefix+".child-chain", f)
	f.Uint64(prefix+".start-parent-block", DefaultConfig.StartParentBlock, "parent chain block from which the pruner starts scanning")
	f.Duration(prefix+".poll-interval", DefaultConfig.PollInterval, "interval between parent chain scans")
	f.Uint64(prefix+".parent-block-chunk-size", DefaultConfig.ParentBlockChunkSize, "max parent chain block range per LookupMessagesInRange call")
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
	closeClients      func()

	nextParentBlock   uint64
	nextDelayedMsgIdx uint64
}

// New dials both chains; the returned Pruner is a no-op when cfg.Enable is false.
func New(ctx context.Context, cfg Config, chainId int64, unfilterQueue chan<- common.Hash) (*Pruner, error) {
	if !cfg.Enable {
		return &Pruner{}, nil
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	parentChainClient, closeParent, err := dial(ctx, &cfg.ParentChain.Connection)
	if err != nil {
		return nil, fmt.Errorf("parent chain: %w", err)
	}
	childChainClient, closeChild, err := dial(ctx, &cfg.ChildChain.Connection)
	if err != nil {
		closeParent()
		return nil, fmt.Errorf("child chain: %w", err)
	}
	closeClients := func() {
		closeChild()
		closeParent()
	}
	p, err := NewWithClients(cfg, chainId, parentChainClient, childChainClient, unfilterQueue)
	if err != nil {
		closeClients()
		return nil, err
	}
	p.closeClients = closeClients
	return p, nil
}

// NewWithClients is the system-test seam: the harness L1 client emulates finality that a raw endpoint lacks.
func NewWithClients(cfg Config, chainId int64, parentChainClient, childChainClient *ethclient.Client, unfilterQueue chan<- common.Hash) (*Pruner, error) {
	if !cfg.Enable {
		return &Pruner{}, nil
	}
	delayedBridge, err := arbnode.NewDelayedBridge(parentChainClient, common.HexToAddress(cfg.ParentChain.Bridge), 0)
	if err != nil {
		return nil, err
	}
	manager, err := precompilesgen.NewArbFilteredTransactionsManager(types.ArbFilteredTransactionsManagerAddress, childChainClient)
	if err != nil {
		return nil, err
	}
	return &Pruner{
		config:            cfg,
		chainId:           big.NewInt(chainId),
		parentChainClient: parentChainClient,
		childChainClient:  childChainClient,
		delayedBridge:     delayedBridge,
		manager:           manager,
		unfilterQueue:     unfilterQueue,
		nextParentBlock:   cfg.StartParentBlock,
	}, nil
}

func dial(ctx context.Context, cfg *rpcclient.ClientConfig) (*ethclient.Client, func(), error) {
	rpcClient := rpcclient.NewRpcClient(func() *rpcclient.ClientConfig { return cfg }, nil)
	if err := rpcClient.Start(ctx); err != nil {
		return nil, nil, err
	}
	client := ethclient.NewClient(rpcClient)
	return client, func() {
		client.Close()
		rpcClient.Close()
	}, nil
}

func (p *Pruner) Start(ctx context.Context) {
	if !p.config.Enable {
		return
	}
	p.StopWaiter.Start(ctx, p)
	if p.config.StartParentBlock == 0 {
		log.Info("pruner scanning from genesis; set pruning.start-parent-block to avoid rescan on each restart")
	}
	p.CallIteratively(p.tick)
}

func (p *Pruner) StopAndWait() {
	if !p.config.Enable {
		return
	}
	p.StopWaiter.StopAndWait()
	if p.closeClients != nil {
		p.closeClients()
	}
}

func (p *Pruner) tick(ctx context.Context) time.Duration {
	behind, err := p.scanAndEnqueueUnfilters(ctx)
	if err != nil {
		log.Warn("pruner tick failed", "err", err)
	}
	if behind {
		return 0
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

// msgGroup keeps the hashes of one delayed message together so the cursor only advances past a message once all of them are unfiltered.
type msgGroup struct {
	DelayedMsgIdx          uint64
	DelayedTxHashes        []common.Hash
	ParentChainBlockNumber uint64
}

type scanResult struct {
	Groups          []msgGroup
	NextParentBlock uint64
	// Behind is true when finalized parent blocks remain beyond this chunk.
	Behind bool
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

	res := &scanResult{NextParentBlock: toBlock + 1, Behind: toBlock < finalizedParentNum}
	for _, msg := range msgs {
		delayedMsgIdx, err := msg.Message.Header.SeqNum()
		if err != nil {
			return nil, fmt.Errorf("delayed message at parent block %d: %w", msg.ParentChainBlockNumber, err)
		}
		if delayedMsgIdx < p.nextDelayedMsgIdx {
			continue
		}
		if !canProcessDelayedMsg(delayedMsgIdx, sequencedDelayedCount) {
			res.NextParentBlock = msg.ParentChainBlockNumber
			res.Behind = false
			return res, nil
		}
		hashes, err := delayedTxHashes(msg.Message, p.chainId)
		if err != nil {
			log.Error("error parsing incoming delayed message", "delayedMsgIdx", delayedMsgIdx, "kind", msg.Message.Header.Kind, "err", err)
			res.NextParentBlock = msg.ParentChainBlockNumber
			res.Behind = false
			return res, nil
		}
		res.Groups = append(res.Groups, msgGroup{
			DelayedMsgIdx:          delayedMsgIdx,
			DelayedTxHashes:        hashes,
			ParentChainBlockNumber: msg.ParentChainBlockNumber,
		})
	}
	return res, nil
}

// scanAndEnqueueUnfilters advances per-group on success; nextParentBlock advances only after every group, so a failure mid-chunk retries cleanly.
// Returns true when the chunk completed and more finalized parent blocks are waiting.
func (p *Pruner) scanAndEnqueueUnfilters(ctx context.Context) (bool, error) {
	res, err := p.scan(ctx)
	if err != nil || res == nil {
		return false, err
	}
	for _, g := range res.Groups {
		if !p.processGroup(ctx, g) {
			return false, nil
		}
		p.nextDelayedMsgIdx = g.DelayedMsgIdx + 1
	}
	p.nextParentBlock = res.NextParentBlock
	log.Info("pruner progress", "nextParentBlock", p.nextParentBlock, "nextDelayedMsgIdx", p.nextDelayedMsgIdx)
	return res.Behind, nil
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
