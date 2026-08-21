// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/offchainlabs/nitro/util/blobs"
)

// TestExternalL1MultiBlobBlock puts two independent blob transactions into a
// single external L1 block and reads every blob back through the harness blob
// reader. Blob throughput rises across the Glamsterdam-era BPO forks
// (EIP-7892), so multiple blob txs per block is routine production behavior;
// this also pins the harness's content-addressed sidecar recording.
func TestExternalL1MultiBlobBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true)
	cleanup := builder.Build(t)
	defer cleanup()

	chainID, err := builder.L1.Client.ChainID(ctx)
	Require(t, err)

	makeBlobTx := func(sender string, payload []byte) (*types.Transaction, []common.Hash, []kzg4844.Blob) {
		builder.L1Info.GenerateAccount(sender)
		builder.L1.FundNewAccount(t, builder.L1Info, "Faucet", builder.L1Info.GetAddress(sender), big.NewInt(1e18))
		kzgBlobs, err := blobs.EncodeBlobs(payload)
		Require(t, err)
		commitments, versionedHashes, err := blobs.ComputeCommitmentsAndHashes(kzgBlobs)
		Require(t, err)
		proofs, sidecarVersion, err := blobs.ComputeProofs(kzgBlobs, commitments)
		Require(t, err)
		to := builder.L1Info.GetAddress("Faucet")
		tx := builder.L1Info.SignTxAs(sender, &types.BlobTx{
			ChainID:    uint256.MustFromBig(chainID),
			Nonce:      0,
			GasTipCap:  uint256.MustFromBig(builder.L1Info.GasPrice),
			GasFeeCap:  uint256.MustFromBig(new(big.Int).Mul(builder.L1Info.GasPrice, big.NewInt(2))),
			Gas:        21000,
			To:         to,
			BlobFeeCap: uint256.NewInt(1e9),
			BlobHashes: versionedHashes,
			Sidecar: &types.BlobTxSidecar{
				Version:     sidecarVersion,
				Blobs:       kzgBlobs,
				Commitments: commitments,
				Proofs:      proofs,
			},
		})
		return tx, versionedHashes, kzgBlobs
	}

	txA, hashesA, blobsA := makeBlobTx("BlobSenderA", []byte("multi-blob test payload A"))
	txB, hashesB, blobsB := makeBlobTx("BlobSenderB", bytes.Repeat([]byte("B"), 200_000)) // >1 blob

	builder.L1.AddTransactionsToSingleBlock(t, []*types.Transaction{txA, txB})
	receiptA, err := builder.L1.EnsureTxSucceeded(txA)
	Require(t, err)
	receiptB, err := builder.L1.EnsureTxSucceeded(txB)
	Require(t, err)
	if receiptA.BlockHash != receiptB.BlockHash {
		t.Fatalf("blob txs landed in different blocks: %s vs %s", receiptA.BlockHash, receiptB.BlockHash)
	}
	if receiptA.BlobGasUsed == 0 || receiptB.BlobGasUsed == 0 {
		t.Fatal("expected both receipts to consume blob gas")
	}
	t.Logf("Block %s carries %d+%d blobs from two txs", receiptA.BlockHash, len(hashesA), len(hashesB))

	// Every blob from both txs must be retrievable for the shared block.
	allHashes := append(append([]common.Hash{}, hashesA...), hashesB...)
	wantBlobs := append(append([]kzg4844.Blob{}, blobsA...), blobsB...)
	got, err := builder.L1.L1BlobReader.Unwrap().GetBlobs(ctx, receiptA.BlockHash, allHashes)
	Require(t, err)
	for i := range wantBlobs {
		if got[i] != wantBlobs[i] {
			t.Fatalf("blob %d (%s) content mismatch", i, allHashes[i])
		}
	}
}
