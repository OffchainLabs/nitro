// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
)

func TestBatchPosterLargeTx(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true)
	builder.execConfig.Sequencer.MaxTxDataSize = 110000
	cleanup := builder.Build(t)
	defer cleanup()

	testClientB, cleanupB := builder.Build2ndNode(t, &SecondNodeParams{})
	defer cleanupB()

	data := make([]byte, 100000)
	_, err := rand.Read(data)
	Require(t, err)
	faucetAddr := builder.L2Info.GetAddress("Faucet")
	gas := builder.L2Info.TransferGas + 20000*uint64(len(data))
	tx := builder.L2Info.PrepareTxTo("Faucet", &faucetAddr, gas, common.Big0, data)
	err = builder.L2.Client.SendTransaction(ctx, tx)
	Require(t, err)
	receiptA, err := builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
	receiptB, err := testClientB.EnsureTxSucceededWithTimeout(tx, time.Second*30)
	Require(t, err)
	if receiptA.BlockHash != receiptB.BlockHash {
		Fatal(t, "receipt A block hash", receiptA.BlockHash, "does not equal receipt B block hash", receiptB.BlockHash)
	}
}

func TestBatchPosterKeepsUp(t *testing.T) {
	t.Skip("This test is for manual inspection and would be unreliable in CI even if automated")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true)
	builder.nodeConfig.BatchPoster.CompressionLevel = brotli.BestCompression
	builder.nodeConfig.BatchPoster.MaxDelay = time.Hour
	builder.execConfig.RPC.RPCTxFeeCap = 1000.
	cleanup := builder.Build(t)
	defer cleanup()

	builder.L2Info.GasPrice = big.NewInt(100e9)

	go func() {
		data := make([]byte, 90000)
		_, err := rand.Read(data)
		if goroutineErrorf(t, ctx, cancel, err, "rand.Read failed: %v", err) {
			return
		}
		for ctx.Err() == nil {
			gas := builder.L2Info.TransferGas + 20000*uint64(len(data))
			tx := builder.L2Info.PrepareTx("Faucet", "Faucet", gas, common.Big0, data)
			err = builder.L2.Client.SendTransaction(ctx, tx)
			if goroutineErrorf(t, ctx, cancel, err, "SendTransaction failed: %v", err) {
				return
			}
			_, err := builder.L2.EnsureTxSucceeded(tx)
			if goroutineErrorf(t, ctx, cancel, err, "EnsureTxSucceeded failed: %v", err) {
				return
			}
		}
	}()

	start := time.Now()
	for {
		time.Sleep(time.Second)
		batches, err := builder.L2.ConsensusNode.GetParentChainDataSource().GetBatchCount()
		Require(t, err)
		if batches == 0 {
			continue
		}
		postedMessages, err := builder.L2.ConsensusNode.GetParentChainDataSource().GetBatchMessageCount(batches - 1)
		Require(t, err)
		haveMessages, err := builder.L2.ConsensusNode.TxStreamer.GetMessageCount()
		Require(t, err)
		duration := time.Since(start)
		fmt.Printf("batches posted: %v over %v (%.2f batches/second)\n", batches, duration, float64(batches)/(float64(duration)/float64(time.Second)))
		fmt.Printf("backlog: %v message\n", haveMessages-postedMessages)
	}
}

func GetBatchCount(t *testing.T, builder *NodeBuilder) uint64 {
	t.Helper()
	sequenceInbox, err := bridgegen.NewSequencerInbox(builder.L1Info.GetAddress("SequencerInbox"), builder.L1.Client)
	Require(t, err)
	batchCount, err := sequenceInbox.BatchCount(&bind.CallOpts{Context: builder.ctx})
	Require(t, err)
	return batchCount.Uint64()
}

func CheckBatchCount(t *testing.T, builder *NodeBuilder, want uint64) {
	t.Helper()
	if got := GetBatchCount(t, builder); got != want {
		t.Fatalf("invalid batch count, want %v, got %v", want, got)
	}
}

func testBatchPosterDelayBuffer(t *testing.T, delayBufferEnabled bool) {
	const messagesPerBatch = 3
	const numBatches = 3
	var threshold uint64
	if delayBufferEnabled {
		threshold = 200
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).
		DefaultConfig(t, true).
		WithDelayBuffer(threshold)
	builder.L2Info.GenerateAccount("User2")
	builder.nodeConfig.BatchPoster.MaxDelay = time.Hour     // set high max-delay so we can test the delay buffer
	builder.nodeConfig.BatchPoster.PollInterval = time.Hour // set a high poll interval to avoid continuous polling
	// and prevent race conditions due to config changes during the test. We'll call MaybePostSequencerBatch manually.
	cleanup := builder.Build(t)
	defer cleanup()
	testClientB, cleanupB := builder.Build2ndNode(t, &SecondNodeParams{})
	defer cleanupB()

	// Advance L1 to force a batch given the delay buffer threshold
	AdvanceL1(t, ctx, builder.L1.Client, builder.L1Info, int(threshold)) // #nosec G115
	initialBatchCount := GetBatchCount(t, builder)
	builder.L2.ConsensusNode.BatchPoster.StopAndWait() // stop batchposter loop so we can manually call MaybePostBatch instead
	for batch := uint64(0); batch < numBatches; batch++ {
		txs := make(types.Transactions, messagesPerBatch)
		for i := range txs {
			txs[i] = builder.L2Info.PrepareTx("Owner", "User2", builder.L2Info.TransferGas, common.Big1, nil)
		}
		SendSignedTxesInBatchViaL1(t, ctx, builder.L1Info, builder.L1.Client, builder.L2.Client, txs)

		// batch poster loop, should do nothing
		_, err := builder.L2.ConsensusNode.BatchPoster.MaybePostSequencerBatch(ctx)
		Require(t, err)

		// Check messages didn't appear in 2nd node
		_, err = WaitForTx(ctx, testClientB.Client, txs[0].Hash(), 100*time.Millisecond)
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			Fatal(t, "expected context-deadline exceeded error, but got:", err)
		}

		// check batch was not posted
		CheckBatchCount(t, builder, initialBatchCount+batch)

		// Advance L1 to force a batch given the delay buffer threshold
		AdvanceL1(t, ctx, builder.L1.Client, builder.L1Info, int(threshold)) // #nosec G115
		if !delayBufferEnabled {
			// If the delay buffer is disabled, set max delay to zero to force it
			CheckBatchCount(t, builder, initialBatchCount+batch)
			builder.nodeConfig.BatchPoster.MaxDelay = 0
			builder.L2.ConsensusConfigFetcher.Set(builder.nodeConfig)
		}
		// Run batch poster loop again, this one should post a batch
		_, err = builder.L2.ConsensusNode.BatchPoster.MaybePostSequencerBatch(ctx)
		Require(t, err)
		for _, tx := range txs {
			_, err := testClientB.EnsureTxSucceeded(tx)
			Require(t, err, "tx not found on second node")
		}
		CheckBatchCount(t, builder, initialBatchCount+batch+1)
		if !delayBufferEnabled {
			builder.nodeConfig.BatchPoster.MaxDelay = time.Hour
			builder.L2.ConsensusConfigFetcher.Set(builder.nodeConfig)
		}
	}
}

func TestBatchPosterDelayBufferEnabled(t *testing.T) {
	testBatchPosterDelayBuffer(t, true)
}

func TestBatchPosterDelayBufferDisabled(t *testing.T) {
	testBatchPosterDelayBuffer(t, false)
}

func TestBatchPosterDelayBufferDontForceNonDelayedMessages(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const threshold = 100
	builder := NewNodeBuilder(ctx).
		DefaultConfig(t, true).
		WithDelayBuffer(threshold)
	builder.L2Info.GenerateAccount("User2")
	builder.nodeConfig.BatchPoster.MaxDelay = time.Hour // set high max-delay so we can test the delay buffer
	cleanup := builder.Build(t)
	defer cleanup()
	testClientB, cleanupB := builder.Build2ndNode(t, &SecondNodeParams{})
	defer cleanupB()

	// Send non-delayed message and advance L1
	initialBatchCount := GetBatchCount(t, builder)
	const numTxs = 3
	txs := make(types.Transactions, numTxs)
	for i := range txs {
		txs[i] = builder.L2Info.PrepareTx("Owner", "User2", builder.L2Info.TransferGas, common.Big1, nil)
	}
	builder.L2.SendWaitTestTransactions(t, txs)
	AdvanceL1(t, ctx, builder.L1.Client, builder.L1Info, threshold)

	// Even advancing the L1, the batch won't be posted because it doesn't contain a delayed message
	CheckBatchCount(t, builder, initialBatchCount)

	builder.L2.ConsensusNode.BatchPoster.StopAndWait() // allow us to modify config and call loop at will
	// Set delay to zero to force non-delayed messages
	builder.nodeConfig.BatchPoster.MaxDelay = 0
	builder.L2.ConsensusConfigFetcher.Set(builder.nodeConfig)
	_, err := builder.L2.ConsensusNode.BatchPoster.MaybePostSequencerBatch(ctx)
	Require(t, err)
	for _, tx := range txs {
		_, err := testClientB.EnsureTxSucceeded(tx)
		Require(t, err, "tx not found on second node")
	}
	CheckBatchCount(t, builder, initialBatchCount+1)
}

func TestParentChainNonEIP7623(t *testing.T) {
	if externall1.ResolveFork(t) >= forks.Amsterdam {
		t.Skip("the EIP-7623 auto-detection probe is not maintained for Amsterdam parent chains")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true)

	// Build L1 and L2
	cleanupL1AndL2 := builder.Build(t)
	defer cleanupL1AndL2()

	// Check if L2's parent chain is using EIP-7623
	latestHeader, err := builder.L2.ConsensusNode.L1Reader.LastHeader(ctx)
	Require(t, err)
	isUsingEIP7623, err := builder.L2.ConsensusNode.BatchPoster.ParentChainIsUsingEIP7623(ctx, latestHeader)
	Require(t, err)
	if !isUsingEIP7623 {
		t.Fatal("L2's parent chain should be using EIP-7623")
	}

	// Build L3
	cleanupL3FirstNode := builder.BuildL3OnL2(t)
	defer cleanupL3FirstNode()

	// Check if L3's parent chain is not using EIP-7623
	latestHeader, err = builder.L3.ConsensusNode.L1Reader.LastHeader(ctx)
	Require(t, err)
	isUsingEIP7623, err = builder.L3.ConsensusNode.BatchPoster.ParentChainIsUsingEIP7623(ctx, latestHeader)
	Require(t, err)
	if isUsingEIP7623 {
		t.Fatal("L3's parent chain should not be using EIP-7623")
	}
}

func TestBatchPosterWithDelayProofsAndBacklog(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const threshold = 10
	builder := NewNodeBuilder(ctx).
		DefaultConfig(t, true).
		WithDelayBuffer(threshold).
		WithL1ClientWrapper(t).
		WithTakeOwnership(false)
	// The filtered batch transactions never confirm, so the data poster would replace them by fee: a
	// second transaction for the same nonce, and the replay below cannot mine both. The fees are always
	// sufficient here, so replacement is purely time-triggered and pushing the first one an hour out
	// disables it for the test window.
	builder.nodeConfig.BatchPoster.DataPoster.ReplacementTimes = []time.Duration{time.Hour}
	cleanup := builder.Build(t)
	defer cleanup()

	initialBatchCount := GetBatchCount(t, builder)

	// Filter batch poster transactions using the L1 client wrapper
	batchPosterAddress := builder.L1Info.GetAddress("Sequencer")
	batchPosterTxsChan := make(chan *types.Transaction, 100)
	builder.L1.ClientWrapper.EnableRawTransactionFilter(batchPosterAddress, batchPosterTxsChan)

	// The data poster still wakes on its own schedule and re-broadcasts each queued transaction
	// unchanged: mainloop.go's tick() takes the min of ReplacementTimes[0] and the un-overridden
	// BlobTxReplacementTimes[0] (1s in the test config), floored to its 10s minWait. Those duplicates
	// are dropped by hash; a different transaction for a known nonce is a fee replacement.
	captured := make(map[uint64]*types.Transaction)
	recordOnePerNonce := func(tx *types.Transaction) {
		prev, seen := captured[tx.Nonce()]
		if !seen {
			captured[tx.Nonce()] = tx
			return
		}
		if prev.Hash() != tx.Hash() {
			Fatal(t, "data poster replaced its transaction for nonce", tx.Nonce(),
				"old hash", prev.Hash(), "fee cap", prev.GasFeeCap(), "new hash", tx.Hash(), "fee cap", tx.GasFeeCap())
		}
	}

	builder.L2Info.GenerateAccount("User2")
	delayedTx := builder.L2Info.PrepareTx("Owner", "User2", builder.L2Info.TransferGas, common.Big1, nil)

	const numBatches = 3
	for i := 0; i < numBatches; i++ {
		// Send transactions using the bridge to generate delay proofs
		SendSignedTxViaL1(t, ctx, builder.L1Info, builder.L1.Client, builder.L2.Client, delayedTx)
		// The batch closing this delayed message is the first transaction with a new nonce.
		timeout := time.After(10 * time.Second)
		for len(captured) < i+1 {
			select {
			case tx := <-batchPosterTxsChan:
				recordOnePerNonce(tx)
			case <-timeout:
				Fatal(t, "Timed out waiting for batch poster tx", i+1, "of", numBatches)
			}
		}
	}
	for drained := false; !drained; {
		select {
		case tx := <-batchPosterTxsChan:
			recordOnePerNonce(tx)
		default:
			drained = true
		}
	}
	if len(captured) != numBatches {
		Fatal(t, "expected", numBatches, "batch poster nonces, captured", len(captured))
	}

	// Verify the filter actually blocked batches from landing on L1.
	batchCountBeforeReplay := GetBatchCount(t, builder)
	if batchCountBeforeReplay != initialBatchCount {
		t.Fatalf("expected filter to block all batches, but %d landed on L1", batchCountBeforeReplay-initialBatchCount)
	}

	// Once the filter is off, the data poster's own re-broadcast can reach L1 before the
	// replay, which L1 reports as already known or, once mined, nonce too low. With one
	// transaction per nonce, the wait below still covers it.
	builder.L1.ClientWrapper.DisableRawTransactionFilter()
	nonces := slices.Sorted(maps.Keys(captured))
	for _, nonce := range nonces {
		err := builder.L1.Client.SendTransaction(ctx, captured[nonce])
		if err != nil && !strings.Contains(err.Error(), "nonce too low") && !strings.Contains(err.Error(), "already known") {
			Require(t, err)
		}
	}
	for _, nonce := range nonces {
		_, err := EnsureTxSucceeded(ctx, builder.L1.Client, captured[nonce])
		Require(t, err)
	}
	CheckBatchCount(t, builder, initialBatchCount+numBatches)
}

func TestBatchPosterActuallyPostsBlobsToL1(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true)
	// Turn on unconditional blob posting
	builder.nodeConfig.BatchPoster.Post4844Blobs = true
	builder.nodeConfig.BatchPoster.IgnoreBlobPrice = true

	// Build L1 + L2
	cleanup := builder.Build(t)
	defer cleanup()
	// Create 2nd node to verify batch gets there
	testClientB, cleanupB := builder.Build2ndNode(t, &SecondNodeParams{})
	defer cleanupB()

	// Post batch and record L1 heights before and after
	l1HeightBeforeBatch, err := builder.L1.Client.BlockNumber(ctx)
	require.NoError(t, err)

	checkBatchPosting(t, ctx, builder, testClientB.Client)

	l1HeightAfterBatch, err := builder.L1.Client.BlockNumber(ctx)
	require.NoError(t, err)

	// Look up the batches posted between the two L1 heights
	seqInbox, err := arbnode.NewSequencerInbox(builder.L1.Client, builder.addresses.SequencerInbox, int64(l1HeightBeforeBatch)) // nolint: gosec
	Require(t, err)
	batches, err := seqInbox.LookupBatchesInRange(ctx, new(big.Int).SetUint64(l1HeightBeforeBatch), new(big.Int).SetUint64(l1HeightAfterBatch))
	Require(t, err)
	require.NotZero(t, len(batches), "no batches found between L1 blocks %d and %d", l1HeightBeforeBatch, l1HeightAfterBatch)

	// Make sure the node has read the batch it posted
	batchCount, err := seqInbox.GetBatchCount(ctx, new(big.Int).SetUint64(l1HeightAfterBatch))
	Require(t, err)
	var nodeBatchCount uint64
	for range 10 {
		nodeBatchCount, err = builder.L2.ConsensusNode.GetParentChainDataSource().GetBatchCount()
		Require(t, err)
		if nodeBatchCount == batchCount {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if nodeBatchCount != batchCount {
		t.Fatalf("batch count from sequencer inbox: %d doesn't match the node's: %d", batchCount, nodeBatchCount)
	}

	for _, batch := range batches {
		sequenceNum := batch.SequenceNumber
		// Wait for the inbox reader to catch up with this batch
		var sequencerMessageBytes []byte
		retryUntilFound(t, ctx, 30, 100*time.Millisecond, fmt.Sprintf("GetSequencerMessageBytes(seq %d)", sequenceNum), "not found in L1 block", func() error {
			var getErr error
			sequencerMessageBytes, _, getErr = builder.L2.ConsensusNode.GetParentChainDataSource().GetSequencerMessageBytes(ctx, sequenceNum)
			return getErr
		})

		blobVersionedHash := common.BytesToHash(sequencerMessageBytes[41:])

		l1Block, err := builder.L1.Client.HeaderByNumber(ctx, big.NewInt(int64(batch.ParentChainBlockNumber))) // nolint: gosec
		Require(t, err)
		require.NotZero(t, l1Block.BlobGasUsed)

		restoredBlobs, err := builder.L1.L1BlobReader.Unwrap().GetBlobs(ctx, l1Block.Hash(), []common.Hash{blobVersionedHash})
		Require(t, err)
		require.Len(t, restoredBlobs, 1)
	}
}

// TestBatchPosterAccessListHotReload posts one batch with use-access-lists on
// (the default for L1 parents) and one after hot-reloading it off, asserting
// the landed batch transactions carry and drop the access list respectively.
func TestBatchPosterAccessListHotReload(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true)
	builder.L2Info.GenerateAccount("User2")
	builder.nodeConfig.BatchPoster.PollInterval = time.Hour // we call MaybePostSequencerBatch manually
	cleanup := builder.Build(t)
	defer cleanup()
	builder.L2.ConsensusNode.BatchPoster.StopAndWait() // stop the loop so the flag flip lands between batches

	postBatchTx := func(phase string) *types.Transaction {
		t.Helper()
		heightBefore, err := builder.L1.Client.BlockNumber(ctx)
		Require(t, err)
		batchCountBefore := GetBatchCount(t, builder)
		builder.L2.TransferBalance(t, "Owner", "User2", common.Big1, builder.L2Info)
		_, err = builder.L2.ConsensusNode.BatchPoster.MaybePostSequencerBatch(ctx)
		Require(t, err)
		pollUntil(t, ctx, 30*time.Second, 100*time.Millisecond, phase+": batch landed on L1", func() bool {
			return GetBatchCount(t, builder) > batchCountBefore
		})
		heightAfter, err := builder.L1.Client.BlockNumber(ctx)
		Require(t, err)
		seqInbox, err := arbnode.NewSequencerInbox(builder.L1.Client, builder.addresses.SequencerInbox, int64(heightBefore)) // #nosec G115
		Require(t, err)
		batches, err := seqInbox.LookupBatchesInRange(ctx, new(big.Int).SetUint64(heightBefore), new(big.Int).SetUint64(heightAfter))
		Require(t, err)
		require.NotZero(t, len(batches), "%s: no batches found between L1 blocks %d and %d", phase, heightBefore, heightAfter)
		tx, err := arbutil.GetLogTransaction(ctx, builder.L1.Client, batches[len(batches)-1].RawLog)
		Require(t, err)
		return tx
	}

	tx := postBatchTx("use-access-lists on")
	require.NotEmpty(t, tx.AccessList(), "batch tx posted with use-access-lists on has no access list")

	builder.nodeConfig.BatchPoster.UseAccessLists = false
	builder.L2.ConsensusConfigFetcher.Set(builder.nodeConfig)

	tx = postBatchTx("use-access-lists off")
	require.Empty(t, tx.AccessList(), "batch tx posted after hot-reloading use-access-lists off still has an access list")
}
