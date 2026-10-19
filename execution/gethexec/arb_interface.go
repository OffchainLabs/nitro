// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"context"

	"github.com/ethereum/go-ethereum/arbitrum"
	"github.com/ethereum/go-ethereum/arbitrum_types"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/timeboost"
)

type TransactionPublisher interface {
	PublishAuctionResolutionTransaction(ctx context.Context, tx *types.Transaction) error
	PublishExpressLaneTransaction(ctx context.Context, msg *timeboost.ExpressLaneSubmission) error
	// PublishTransactionWithReceipt publishes tx and returns its receipt. (nil, nil) means not
	// handled, and geth submits the tx itself, so it must never be returned once tx was sent.
	PublishTransactionWithReceipt(ctx context.Context, tx *types.Transaction, params arbitrum_types.RequestParams) (map[string]interface{}, error)
	PublishTransaction(ctx context.Context, tx *types.Transaction, options *arbitrum_types.ConditionalOptions) error
	CheckHealth(ctx context.Context) error
	Initialize(context.Context) error
	Start(context.Context) error
	StopAndWait()
	Started() bool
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

var _ arbitrum.ArbInterface = (*ArbInterface)(nil)

// PublishTransactionWithReceipt implements arbitrum.ArbInterface; geth calls it only with
// tx-sync-via-publisher on.
func (a *ArbInterface) PublishTransactionWithReceipt(ctx context.Context, tx *types.Transaction, params arbitrum_types.RequestParams) (map[string]interface{}, error) {
	return a.txPublisher.PublishTransactionWithReceipt(ctx, tx, params)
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
