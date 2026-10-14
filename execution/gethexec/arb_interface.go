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
	PublishTransaction(ctx context.Context, tx *types.Transaction, options *arbitrum_types.ConditionalOptions) error
	CheckHealth(ctx context.Context) error
	Initialize(context.Context) error
	Start(context.Context) error
	StopAndWait()
	Started() bool
}

// SyncTransactionPublisher is a TransactionPublisher that can answer eth_sendRawTransactionSync
// itself instead of the node waiting for the block.
type SyncTransactionPublisher interface {
	ServesTransactionSync() bool
	PublishTransactionSync(ctx context.Context, tx *types.Transaction, timeout time.Duration) (map[string]interface{}, error)
}

type ArbInterface struct {
	blockchain  *core.BlockChain
	node        *ExecutionNode
	txPublisher TransactionPublisher
}

func NewArbInterface(blockchain *core.BlockChain, txPublisher TransactionPublisher) (*ArbInterface, error) {
	return &ArbInterface{
		blockchain:  blockchain,
		txPublisher: txPublisher,
	}, nil
}

func (a *ArbInterface) Initialize(node *ExecutionNode) {
	a.node = node
}

func (a *ArbInterface) PublishTransaction(ctx context.Context, tx *types.Transaction, options *arbitrum_types.ConditionalOptions) error {
	return a.txPublisher.PublishTransaction(ctx, tx, options)
}

var _ arbitrum.SyncTxPublisher = (*ArbInterface)(nil)

// PublishTransactionSync implements arbitrum.SyncTxPublisher.
func (a *ArbInterface) PublishTransactionSync(ctx context.Context, tx *types.Transaction, timeout time.Duration) (map[string]interface{}, bool, error) {
	publisher, ok := a.txPublisher.(SyncTransactionPublisher)
	if !ok || !publisher.ServesTransactionSync() {
		return nil, false, nil
	}
	receipt, err := publisher.PublishTransactionSync(ctx, tx, timeout)
	return receipt, true, err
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
