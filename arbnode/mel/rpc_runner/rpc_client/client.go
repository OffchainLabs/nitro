// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package melrpcclient reaches a remote MEL provider over the "meldataprovider" namespace.
//
// TODO(NIT-5724): getProofData is a stub. The proof-data API defines the real request —
// target block, MELConfig address, required inbox inputs — and a response carrying preimages
// keyed by type and hash.
package melrpcclient

import (
	"context"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/arbnode/mel"
	"github.com/offchainlabs/nitro/util/rpcclient"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

// ErrProofDataNotSupported is returned when the provider has no proof-data implementation yet.
var ErrProofDataNotSupported = errors.New("getProofData not yet supported")

type Client struct {
	stopwaiter.StopWaiter
	client *rpcclient.RpcClient
}

func NewClient(config rpcclient.ClientConfigFetcher, stack *node.Node) *Client {
	return &Client{
		client: rpcclient.NewRpcClient(config, stack),
	}
}

func (c *Client) Start(ctxIn context.Context) error {
	c.StopWaiter.Start(ctxIn, c)
	return c.client.Start(c.GetContext())
}

func (c *Client) StopAndWait() {
	c.StopWaiter.StopAndWait()
	c.client.Close()
}

// GetProofData requests proof data for the provider's target snapshot.
func (c *Client) GetProofData(ctx context.Context) error {
	return convertError(c.client.CallContext(ctx, nil, mel.RPCNamespace+"_getProofData"))
}

// convertError rebuilds the sentinels consumers branch on, since JSON-RPC flattens errors to
// strings. Mirrors execution/rpcclient.convertError.
func convertError(err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), ErrProofDataNotSupported.Error()) {
		return ErrProofDataNotSupported
	}
	return err
}
