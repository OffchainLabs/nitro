// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"slices"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
)

var parentChainSigner = types.LatestSignerForChainID(externall1.ChainID)

// ParentChainFaultInjector injects faults into one node's parent-chain client and
// blob reader. Each fault stays off until the scenario arms it.
type ParentChainFaultInjector struct {
	mu       sync.Mutex
	holdFrom common.Address
	held     []*types.Transaction
	blobErr  error
}

// HoldTransactions keeps each eth_sendRawTransaction from `from`, answering it as
// if it succeeded. It drops the transactions an earlier hold kept.
func (f *ParentChainFaultInjector) HoldTransactions(from common.Address) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holdFrom = from
	f.held = nil
}

// HeldTransactions returns the held transactions in the order the node first sent
// them. A rebroadcast of a held transaction isn't listed twice.
func (f *ParentChainFaultInjector) HeldTransactions() []*types.Transaction {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.held)
}

// StopHolding lets the node's sends reach the parent chain again. It doesn't send
// the transactions already held.
func (f *ParentChainFaultInjector) StopHolding() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holdFrom = common.Address{}
}

// FailBlobReads makes the node's blob reads return err until RestoreBlobReads.
func (f *ParentChainFaultInjector) FailBlobReads(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blobErr = err
}

// RestoreBlobReads lets the node's blob reads through again.
func (f *ParentChainFaultInjector) RestoreBlobReads() {
	f.FailBlobReads(nil)
}

// hold reports whether f holds the eth_sendRawTransaction with these args,
// recording the transaction if so.
func (f *ParentChainFaultInjector) hold(args []any) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.holdFrom == (common.Address{}) {
		return false
	}
	tx, _, err := externall1.TransactionFromRPCArgs(args)
	if err != nil {
		return false
	}
	from, err := types.Sender(parentChainSigner, tx)
	if err != nil || from != f.holdFrom {
		return false
	}
	if !slices.ContainsFunc(f.held, func(h *types.Transaction) bool { return h.Hash() == tx.Hash() }) {
		f.held = append(f.held, tx)
	}
	return true
}

func (f *ParentChainFaultInjector) blobReadErr() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.blobErr
}

// injectParentChainFaults puts a new ParentChainFaultInjector in front of b's
// parent-chain client and blob reader.
func (b *nodeBoot) injectParentChainFaults() {
	b.faults = new(ParentChainFaultInjector)
	b.l1Client = ethclient.NewClient(&faultClient{ClientInterface: b.l1Client.Client(), f: b.faults})
	if b.blobReader.IsSome() {
		b.blobReader = containers.Some[daprovider.BlobReader](&faultBlobReader{inner: b.blobReader.Unwrap(), f: b.faults})
	}
}

type faultClient struct {
	rpc.ClientInterface
	f *ParentChainFaultInjector
}

func (c *faultClient) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if method == "eth_sendRawTransaction" && c.f.hold(args) {
		return nil
	}
	return c.ClientInterface.CallContext(ctx, result, method, args...)
}

// Close leaves the connection open, because env.L1 and the other nodes share it.
func (c *faultClient) Close() {}

type faultBlobReader struct {
	inner daprovider.BlobReader
	f     *ParentChainFaultInjector
}

func (r *faultBlobReader) GetBlobs(ctx context.Context, batchBlockHash common.Hash, versionedHashes []common.Hash) ([]kzg4844.Blob, error) {
	if err := r.f.blobReadErr(); err != nil {
		return nil, err
	}
	return r.inner.GetBlobs(ctx, batchBlockHash, versionedHashes)
}

func (r *faultBlobReader) Initialize(ctx context.Context) error {
	return r.inner.Initialize(ctx)
}
