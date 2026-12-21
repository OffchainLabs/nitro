// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package batching

import (
	"bytes"
	"math/big"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbcompress"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/solgen/go/node_interfacegen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

const (
	findBatchTxsPerBatch = 5
	findBatchBatches     = 3
)

func init() {
	systest.Test(testRunFindBatch,
		systest.WithL1(),
		// The scenario posts every batch itself, so a block that the sequencer makes on its own
		// would conflict with them. The tx that sets up a chain owner would go in such a block.
		systest.WithoutChainOwner(),
		systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
			c.Node.BatchPoster.Enable = false
			c.Node.DelayedSequencer.Enable = false
		}))
}

func testRunFindBatch(env *systest.Env) {
	env.L2.Info.GenerateAccount("Destination")
	var last uint64
	for range findBatchBatches {
		last = postBatch(env, buildTransferBatch(env))
	}
	waitForBatchExecuted(env, last)

	nodeInterface, err := node_interfacegen.NewNodeInterface(types.NodeInterfaceAddress, env.L2.Client)
	env.Require(err)
	source := env.L2.Consensus().GetParentChainDataSource()
	minL1Head := env.L1.BlockNumber()
	env.L2.WaitForParentHead(minL1Head)
	for block := uint64(0); block < findBatchTxsPerBatch*findBatchBatches; block++ {
		batch, err := nodeInterface.FindBatchContainingBlock(env.L2.CallOpts(), block)
		env.Require(err)
		var batchFromRPC uint64
		env.Require(env.L2.Client.Client().CallContext(env.Ctx, &batchFromRPC, "arb_findBatchContainingBlock", block))
		env.Equal(batch, batchFromRPC, "block %d: NodeInterface and arb_findBatchContainingBlock disagree", block)
		want := uint64(0)
		if block > 0 {
			want = 1 + (block-1)/findBatchTxsPerBatch
		}
		env.Equal(want, batch, "batch containing block %d", block)

		batchL1Block, err := source.GetBatchParentChainBlock(batch)
		env.Require(err)
		l2Block, err := env.L2.Client.BlockByNumber(env.Ctx, new(big.Int).SetUint64(block))
		env.Require(err)
		fromNodeInterface, fromRPC := env.L2.L1Confirmations(l2Block)
		maxL1Head := env.L1.BlockNumber()
		for _, confirmations := range []uint64{fromNodeInterface, fromRPC} {
			env.True(confirmations >= minL1Head-batchL1Block && confirmations <= maxL1Head-batchL1Block,
				"block %d: %d L1 confirmations, want %d to %d", block, confirmations, minL1Head-batchL1Block, maxL1Head-batchL1Block)
		}
	}
}

// buildTransferBatch returns a batch that contains one L2 block per transfer, because
// each transfer is a separate L2 message.
func buildTransferBatch(env *systest.Env) []byte {
	var batch bytes.Buffer
	for i := range findBatchTxsPerBatch {
		tx := env.L2.Info.PrepareTx("Owner", "Destination", 1000000, big.NewInt(int64(i)), nil)
		env.Require(writeTxToBatch(&batch, tx))
	}
	compressed, err := arbcompress.CompressWell(batch.Bytes())
	env.Require(err)
	return append([]byte{daprovider.BrotliMessageHeaderByte}, compressed...)
}
