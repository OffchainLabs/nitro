// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package mel

import (
	"context"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/util/rpcclient"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

// ProofDataSchemaVersion is the getProofData request schema this client writes.
const ProofDataSchemaVersion uint64 = 1

var ErrUnsupportedSchemaVersion = errors.New("unsupported proof data schema version")

// ProofDataRequest names the accumulators to read off the Bridge the MEL config names, and the
// parent chain block to read them at.
type ProofDataRequest struct {
	Version          uint64         `json:"version"`
	BlockHash        common.Hash    `json:"blockHash"`
	MelConfigAddress common.Address `json:"melConfigAddress"`
	DelayedIndices   []uint64       `json:"delayedIndices"`
	BatchIndices     []uint64       `json:"batchIndices"`
}

// Client reaches a MEL proof data provider, nitro-reth's mel-provider, over the
// "mel" namespace.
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

// SupportedSchemaVersions lists the getProofData request schemas the provider accepts.
func (c *Client) SupportedSchemaVersions(ctx context.Context) ([]uint64, error) {
	var versions []uint64
	if err := c.client.CallContext(ctx, &versions, RPCNamespace+"_getSupportedSchemaVersions"); err != nil {
		return nil, convertError(err)
	}
	return versions, nil
}

// GetProofData fetches the preimages a replay needs to read req's accumulators, keyed by type
// and hash as DA providers key theirs.
func (c *Client) GetProofData(ctx context.Context, req ProofDataRequest) (daprovider.PreimagesMap, error) {
	var result daprovider.PreimagesResult
	if err := c.client.CallContext(ctx, &result, RPCNamespace+"_getProofData", req); err != nil {
		return nil, convertError(err)
	}
	return result.Preimages, nil
}

// convertError rebuilds the sentinels consumers branch on, since JSON-RPC flattens errors to
// strings. Mirrors execution/rpcclient.convertError.
func convertError(err error) error {
	if strings.Contains(err.Error(), ErrUnsupportedSchemaVersion.Error()) {
		return ErrUnsupportedSchemaVersion
	}
	return err
}
