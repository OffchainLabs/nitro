// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"context"
	"time"

	"github.com/ethereum/go-ethereum/arbitrum"
	"github.com/ethereum/go-ethereum/arbitrum_types"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/timeboost"
)

type TransactionPublisher interface {
	PublishAuctionResolutionTransaction(ctx context.Context, tx *types.Transaction) error
	PublishExpressLaneTransaction(ctx context.Context, msg *timeboost.ExpressLaneSubmission) error
	// PublishTransactionSync answers eth_sendRawTransactionSync. When served is false, geth submits
	// the tx and waits for the block locally.
	PublishTransactionSync(ctx context.Context, tx *types.Transaction, timeout time.Duration) (receipt map[string]interface{}, served bool, err error)
	PublishTransaction(ctx context.Context, tx *types.Transaction, options *arbitrum_types.ConditionalOptions) error
	CheckHealth(ctx context.Context) error
	Initialize(context.Context) error
	Start(context.Context) error
	StopAndWait()
	Started() bool
}

type ArbInterface struct {
	blockchain       *core.BlockChain
	node             *ExecutionNode
	txPublisher      TransactionPublisher
	forwardSyncCalls bool
}

func NewArbInterface(blockchain *core.BlockChain, txPublisher TransactionPublisher, forwardSyncCalls bool) (*ArbInterface, error) {
	return &ArbInterface{
		blockchain:       blockchain,
		txPublisher:      txPublisher,
		forwardSyncCalls: forwardSyncCalls,
	}, nil
}

func (a *ArbInterface) Initialize(node *ExecutionNode) {
	a.node = node
}

func (a *ArbInterface) PublishTransaction(ctx context.Context, tx *types.Transaction, options *arbitrum_types.ConditionalOptions) error {
	return a.txPublisher.PublishTransaction(ctx, tx, options)
}

var _ arbitrum.SyncTxPublisher = (*ArbInterface)(nil)

// PublishTransactionSync implements arbitrum.SyncTxPublisher. Without forward-sync-calls it
// leaves the call to geth's local wait before any precheck runs.
func (a *ArbInterface) PublishTransactionSync(ctx context.Context, tx *types.Transaction, timeout time.Duration) (map[string]interface{}, bool, error) {
	if !a.forwardSyncCalls {
		return nil, false, nil
	}
	return a.txPublisher.PublishTransactionSync(ctx, tx, timeout)
}

func (a *ArbInterface) PublishExpressLaneTransaction(ctx context.Context, msg *timeboost.JsonExpressLaneSubmission) error {
	goMsg, err := timeboost.JsonSubmissionToGo(msg)
	if err != nil {
		return err
	}
	return a.txPublisher.PublishExpressLaneTransaction(ctx, goMsg)
}

func (a *ArbInterface) PublishAuctionResolutionTransaction(ctx context.Context, tx *types.Transaction) error {
	return a.txPublisher.PublishAuctionResolutionTransaction(ctx, tx)
}

// might be used before Initialize
func (a *ArbInterface) BlockChain() *core.BlockChain {
	return a.blockchain
}

func (a *ArbInterface) ArbNode() interface{} {
	return a.node
}
