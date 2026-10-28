// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
)

type recordingRPC struct {
	rpc.ClientInterface
	methods []string
}

func (r *recordingRPC) CallContext(_ context.Context, _ any, method string, _ ...any) error {
	r.methods = append(r.methods, method)
	return nil
}

type fakeBlobReader struct{ initialized bool }

func (r *fakeBlobReader) GetBlobs(context.Context, common.Hash, []common.Hash) ([]kzg4844.Blob, error) {
	return []kzg4844.Blob{{}}, nil
}

func (r *fakeBlobReader) Initialize(context.Context) error {
	r.initialized = true
	return nil
}

func signedTx(t *testing.T, key *ecdsa.PrivateKey, nonce uint64) *types.Transaction {
	t.Helper()
	tx, err := types.SignNewTx(key, parentChainSigner, &types.DynamicFeeTx{
		ChainID: externall1.ChainID, Nonce: nonce, Gas: 21000,
	})
	require.NoError(t, err)
	return tx
}

func newFaultyBoot(t *testing.T, blobs daprovider.BlobReader) (*nodeBoot, *recordingRPC) {
	t.Helper()
	inner := &recordingRPC{}
	b := &nodeBoot{l1Client: ethclient.NewClient(inner), blobReader: containers.Some(blobs)}
	b.injectParentChainFaults()
	return b, inner
}

func TestParentChainFaultsHoldOnlyTheChosenSender(t *testing.T) {
	ctx := t.Context()
	poster, err := crypto.GenerateKey()
	require.NoError(t, err)
	other, err := crypto.GenerateKey()
	require.NoError(t, err)
	b, inner := newFaultyBoot(t, &fakeBlobReader{})
	b.faults.HoldTransactions(crypto.PubkeyToAddress(poster.PublicKey))

	held := signedTx(t, poster, 0)
	require.NoError(t, b.l1Client.SendTransaction(ctx, held))
	require.NoError(t, b.l1Client.SendTransaction(ctx, held))
	require.NoError(t, b.l1Client.SendTransaction(ctx, signedTx(t, other, 0)))
	_, err = b.l1Client.ChainID(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"eth_sendRawTransaction", "eth_chainId"}, inner.methods)
	got := b.faults.HeldTransactions()
	require.Len(t, got, 1, "a rebroadcast is held once")
	require.Equal(t, held.Hash(), got[0].Hash())

	b.faults.StopHolding()
	require.NoError(t, b.l1Client.SendTransaction(ctx, signedTx(t, poster, 1)))
	require.Len(t, inner.methods, 3, "a send after StopHolding reaches the inner client")
	require.Len(t, b.faults.HeldTransactions(), 1, "StopHolding keeps the held transactions")
	b.faults.HoldTransactions(crypto.PubkeyToAddress(poster.PublicKey))
	require.Empty(t, b.faults.HeldTransactions(), "a new hold drops the earlier hold's transactions")
}

func TestParentChainFaultsFailBlobReadsUntilRestored(t *testing.T) {
	ctx := t.Context()
	stub := &fakeBlobReader{}
	b, _ := newFaultyBoot(t, stub)
	reader := b.blobReader.Unwrap()
	if err := reader.Initialize(ctx); err != nil || !stub.initialized {
		t.Fatalf("Initialize = %v, initialized the inner reader: %v", err, stub.initialized)
	}

	injected := errors.New("injected")
	b.faults.FailBlobReads(injected)
	if _, err := reader.GetBlobs(ctx, common.Hash{}, nil); !errors.Is(err, injected) {
		t.Fatalf("GetBlobs = %v, want the injected error", err)
	}
	b.faults.RestoreBlobReads()
	if blobs, err := reader.GetBlobs(ctx, common.Hash{}, nil); err != nil || len(blobs) != 1 {
		t.Fatalf("GetBlobs after restore = %d blobs, %v; want the inner reader's", len(blobs), err)
	}
}

func TestParentChainFaultsFailsOnUndeclaredNode(t *testing.T) {
	h := &L2Handle{ChainHandle: ChainHandle{name: "l2"}, boot: &nodeBoot{}}
	if failures := failuresOf(&h.ChainHandle, func() { h.ParentChainFaults() }); len(failures) != 1 {
		t.Fatalf("ParentChainFaults on an undeclared node reported %v, want one failure", failures)
	}
}
