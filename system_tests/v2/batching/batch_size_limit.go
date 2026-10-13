// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package batching

import (
	"bytes"
	"io"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/offchainlabs/nitro/arbcompress"
	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbos"
	"github.com/offchainlabs/nitro/arbstate"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

const (
	senderAccount            = "Sender"
	receiverAccount          = "Receiver"
	transferAmount           = 1000000
	newUncompressedSizeLimit = params.DefaultMaxUncompressedBatchSize * 2
)

func batchSizeLimitOptions() []systest.TestOption {
	return []systest.TestOption{
		systest.WithL1(),
		// The owner step would sequence a block of its own, which waitForBatchExecuted mistakes for the batch's.
		systest.WithoutChainOwner(),
		systest.WithNodeConfigOverride(func(c *arbnode.Config) { c.BatchPoster.Enable = false }),
		systest.WithGenesisAccount(senderAccount, big.NewInt(1e18)),
	}
}

var batchSizeLimitTests = []systest.Scenario{
	systest.Test(testRunTooBigBatchGetsRejected, batchSizeLimitOptions()...),
	systest.Test(testRunCanIncreaseBatchSizeLimit, append(batchSizeLimitOptions(),
		systest.WithChainConfigOverride(func(c *params.ChainConfig) {
			c.ArbitrumChainParams.MaxUncompressedBatchSize = newUncompressedSizeLimit
		}))...),
}

func testRunTooBigBatchGetsRejected(env *systest.Env) {
	postBigBatch(env, common.Big0)
}

func testRunCanIncreaseBatchSizeLimit(env *systest.Env) {
	postBigBatch(env, big.NewInt(transferAmount))
}

// postBigBatch posts buildBigBatch's batch and checks the receiver's balance once L2 has executed it.
func postBigBatch(env *systest.Env, wantReceiverBalance *big.Int) {
	env.L2.Info.GenerateAccount(receiverAccount)
	receiver := env.L2.Info.GetAddress(receiverAccount)
	env.EqualBig(common.Big0, env.L2.BalanceAt(receiver), "receiver balance before the batch")
	head, err := env.L2.Client.BlockNumber(env.Ctx)
	env.Require(err)
	env.Equal(uint64(0), head, "L2 sequenced a block before the batch, which waitForBatchExecuted would take for the batch's")

	waitForBatchExecuted(env, postBatch(env, buildBigBatch(env)))
	env.EqualBig(wantReceiverBalance, env.L2.BalanceAt(receiver), "receiver balance after the batch")
}

// waitForBatchExecuted waits until L2 has executed every message up to the end of batchNum.
func waitForBatchExecuted(env *systest.Env, batchNum uint64) {
	env.L2.WaitForBatchCount(batchNum + 1)
	count, err := env.L2.Consensus.GetParentChainDataSource().GetBatchMessageCount(batchNum)
	env.Require(err)
	env.WaitFor("L2 to execute the posted batch", func() bool {
		processed, err := env.L2.Consensus.TxStreamer.GetProcessedMessageCount(env.Ctx)
		env.Require(err)
		return processed >= count
	})
}

// buildBigBatch builds a batch that:
// - consists of a valid transfer tx followed by highly compressible trash data
// - has an uncompressed size larger than DefaultMaxUncompressedBatchSize but less than newUncompressedSizeLimit
// - has a compressed size smaller than the allowed calldata batch size for the test batch poster
// - is already compressed and has the appropriate header byte
func buildBigBatch(env *systest.Env) []byte {
	batchBuffer := bytes.NewBuffer([]byte{})

	// The transfer is the indicator of whether the batch was processed.
	standardTx := env.L2.Info.PrepareTx(senderAccount, receiverAccount, 1000000, big.NewInt(transferAmount), []byte{})
	env.Require(writeTxToBatch(batchBuffer, standardTx))

	batchBuffer.Write(bytes.Repeat([]byte{0xff}, params.DefaultMaxUncompressedBatchSize))

	compressed, err := arbcompress.CompressWell(batchBuffer.Bytes())
	env.Require(err)

	uncompressedSize, compressedSize := len(batchBuffer.Bytes()), len(compressed)
	env.True(uncompressedSize > params.DefaultMaxUncompressedBatchSize, "uncompressed size %d", uncompressedSize)
	env.True(uncompressedSize < newUncompressedSizeLimit, "uncompressed size %d", uncompressedSize)
	env.True(compressedSize < arbnode.TestBatchPosterConfig.MaxCalldataBatchSize, "compressed size %d", compressedSize)

	return append([]byte{daprovider.BrotliMessageHeaderByte}, compressed...)
}

func writeTxToBatch(writer io.Writer, tx *types.Transaction) error {
	txData, err := tx.MarshalBinary()
	if err != nil {
		return err
	}
	segment := append([]byte{arbstate.BatchSegmentKindL2Message, arbos.L2MessageKind_SignedTx}, txData...)
	return rlp.Encode(writer, segment)
}

// postBatch posts batch straight to the SequencerInbox and returns its sequence number.
func postBatch(env *systest.Env, batch []byte) uint64 {
	seqNum := new(big.Int).Lsh(common.Big1, 256)
	seqNum.Sub(seqNum, common.Big1)

	seqInbox := env.L1.SequencerInbox()
	sequencer := env.L1.TransactOpts("Sequencer")
	tx, err := seqInbox.AddSequencerL2BatchFromOrigin8f111f3c(&sequencer, seqNum, batch, big.NewInt(1), common.Address{}, big.NewInt(0), big.NewInt(0))
	env.Require(err)
	receipt := env.L1.EnsureTxSucceeded(tx)

	for _, log := range receipt.Logs {
		event, err := seqInbox.ParseSequencerBatchDelivered(*log)
		if err == nil {
			env.True(event.BatchSequenceNumber.IsUint64(), "BatchSequenceNumber is not uint64")
			return event.BatchSequenceNumber.Uint64()
		}
	}
	env.True(false, "SequencerBatchDelivered event not found in receipt logs")
	return 0
}
