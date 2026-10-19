// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package mel

import (
	"context"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/util/rpcclient"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

// ProofDataRequest names the accumulators to read off the Bridge the MEL config names, and the
// parent chain block to read them at.
type ProofDataRequest struct {
	BlockHash        common.Hash    `json:"blockHash"`
	MelConfigAddress common.Address `json:"melConfigAddress"`
	DelayedIndices   []uint64       `json:"delayedIndices"`
	BatchIndices     []uint64       `json:"batchIndices"`
}

// ProofDataResult is getProofDataV1's answer: the preimages a replay needs, by type and hash,
// in Ethereum JSON-RPC conventions like the request.
type ProofDataResult struct {
	Preimages map[arbutil.PreimageType]map[common.Hash]hexutil.Bytes `json:"preimages"`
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

// GetProofDataV1 fetches the preimages a replay needs to read req's accumulators, keyed by type
// and hash as DA providers key theirs. The version is in the method name, as in the Engine API:
// a provider without it answers "method not found", and a later MEL version adds GetProofDataV2
// with its own request type.
func (c *Client) GetProofDataV1(ctx context.Context, req ProofDataRequest) (daprovider.PreimagesMap, error) {
	var result ProofDataResult
	if err := c.client.CallContext(ctx, &result, RPCNamespace+"_getProofDataV1", req); err != nil {
		return nil, err
	}
	preimages := make(daprovider.PreimagesMap, len(result.Preimages))
	for preimageType, bucket := range result.Preimages {
		values := make(map[common.Hash][]byte, len(bucket))
		for hash, value := range bucket {
			values[hash] = value
		}
		preimages[preimageType] = values
	}
	return preimages, nil
}
