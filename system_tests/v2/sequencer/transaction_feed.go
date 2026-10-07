// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/transactionfeed"
	"github.com/offchainlabs/nitro/util/arbmath"
)

var transactionFeedTests = []systest.Scenario{
	systest.Test(testRunTransactionFeedDelivery, withTransactionFeed()),
	systest.Test(testRunTransactionFeedRoundEnd, withTransactionFeed()),
	systest.Test(testRunTransactionFeedContractCreation, withTransactionFeed()),
	systest.Test(testRunTransactionFeedOrdering, withTransactionFeed()),
	systest.Test(testRunTransactionFeedManualRetryableRedeem, withTransactionFeed(), systest.WithL1()),
	systest.Test(testRunTransactionFeedCascadingRedeemRollback, withTransactionFeed(), systest.WithL1(),
		systest.WithArbOS(params.ArbosVersion_60),
		systest.WithArbOSInit(params.ArbOSInit{TransactionFilteringEnabled: true}), systest.WithAddressFilter()),
	systest.Test(testRunTransactionFeedDisabled),
	systest.Test(testRunTransactionFeedMultipleSubscribers, withTransactionFeed()),
	systest.Test(testRunTransactionFeedDynamicFeeTx, withTransactionFeed()),
	systest.Test(testRunTransactionFeedEffectiveGasPriceWithTips, withTransactionFeed(), withPGA),
	// Another scenario's slow eviction would raise the same process-wide counter and hide a missed one.
	// Pinning the scheme keeps the exclusive run to one matrix cell.
	systest.Test(testRunTransactionFeedSlowConsumerEviction, systest.WithExclusive(),
		systest.WithStateScheme(systest.StateSchemeHash), withTransactionFeed(func(c *transactionfeed.ServerConfig) {
			c.ClientBuf = 4
			// An hour-long write timeout keeps the stalled client's writer blocked until slow eviction.
			c.WriteTimeout = time.Hour
		})),
	systest.Test(testRunTransactionFeedAbruptDisconnect, withTransactionFeed()),
	systest.Test(testRunTransactionFeedStopAndWaitWithClients, withTransactionFeed()),
	systest.Test(testRunTransactionFeedDelayedSequencerBroadcast, withTransactionFeed(), systest.WithL1()),
	systest.Test(testRunTransactionFeedReorgRebroadcast, withTransactionFeed()),
	systest.Test(testRunTransactionFeedInactiveSequencer, withTransactionFeed(), systest.WithRPCEndpoints(),
		systest.WithMultiNode(systest.FollowerSequences())),
}

func transferToNewAccount(env *systest.Env, name string, amount *big.Int) (*types.Transaction, *types.Receipt) {
	env.L2.Info.GenerateAccount(name)
	return env.L2.TransferBalance("Owner", name, amount)
}

func testRunTransactionFeedDelivery(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()

	tx, receipt := transferToNewAccount(env, "User2", big.NewInt(1e12))

	m := feed.awaitOne(tx.Hash())
	env.Equal(transactionfeed.MessageV2, m.Version, "feed message version")
	env.Equal(transactionfeed.MessageKindTransaction, m.Kind, "feed message kind")
	requireFeedMatchesReceipt(env, m, receipt)
	env.Empty(m.Transaction.Receipt.ContractAddress, "contract_address of a value transfer")
	env.True(strings.HasPrefix(m.Transaction.Receipt.EffectiveGasPrice, "0x"), "effective_gas_price not hex: %q", m.Transaction.Receipt.EffectiveGasPrice)
	env.True(strings.HasPrefix(m.Transaction.Receipt.BaseFee, "0x"), "base_fee not hex: %q", m.Transaction.Receipt.BaseFee)
	requireRawTx(env, m, tx)

	feed.awaitOne(blockInternalTxHash(env, receipt.BlockNumber))
	feed.requireExactly(map[common.Hash]int{tx.Hash(): 1})
}

func testRunTransactionFeedRoundEnd(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()

	tx, receipt := transferToNewAccount(env, "User2", big.NewInt(1e12))
	blockNumber := receipt.BlockNumber.Uint64()

	txMsg := feed.awaitOne(tx.Hash())
	end := feed.awaitRoundEnd(blockNumber)
	env.Equal(transactionfeed.MessageV2, end.Version, "RoundEnd version")
	env.Equal(transactionfeed.MessageKindRoundEnd, end.Kind, "RoundEnd kind")
	env.Zero(end.PGARound, "pga_round of the RoundEnd")
	env.True(end.TimestampMs >= txMsg.TimestampMs,
		"RoundEnd timestamp %d is earlier than its tx's, %d", end.TimestampMs, txMsg.TimestampMs)
	feed.requireBlockRounds(blockNumber, 0)
}

func testRunTransactionFeedContractCreation(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()

	auth := env.L2.TransactOpts("Owner")
	deployAddr, deployTx, _, err := localgen.DeploySimple(&auth, env.L2.Client)
	env.Require(err, "deploy Simple")
	receipt := env.L2.EnsureTxSucceeded(deployTx)

	m := feed.awaitOne(deployTx.Hash())
	requireFeedMatchesReceipt(env, m, receipt)
	env.True(strings.EqualFold(m.Transaction.Receipt.ContractAddress, deployAddr.Hex()),
		"contract_address mismatch: feed=%q deployed=%v", m.Transaction.Receipt.ContractAddress, deployAddr)

	feed.requireExactly(map[common.Hash]int{deployTx.Hash(): 1})
}

func testRunTransactionFeedOrdering(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()

	recipients := []string{"User2", "User3", "User4"}
	msgs := make([]*transactionfeed.TransactionFeedMessage, len(recipients))
	want := make(map[common.Hash]int, len(recipients))
	for i, name := range recipients {
		tx, receipt := transferToNewAccount(env, name, big.NewInt(1e12))
		msgs[i] = feed.awaitOne(tx.Hash())
		requireFeedMatchesReceipt(env, msgs[i], receipt)
		// Without the PGA orderer, which needs tip collection, every message reports round 0.
		env.Zero(msgs[i].PGARound, "pga_round of tx %d", i)
		want[tx.Hash()] = 1
	}

	for i := 1; i < len(msgs); i++ {
		prev, curr := msgs[i-1].Transaction, msgs[i].Transaction
		env.True(curr.BlockNumber > prev.BlockNumber || (curr.BlockNumber == prev.BlockNumber && curr.TxIndex > prev.TxIndex),
			"tx %d at block %d index %d is not after tx %d at block %d index %d",
			i, curr.BlockNumber, curr.TxIndex, i-1, prev.BlockNumber, prev.TxIndex)
	}

	feed.requireExactly(want)
}

// createRetryableTicket submits a retryable from L1 and returns its L2 submission receipt. A zero
// gasLimit schedules no auto-redeem and leaves the ticket for a manual one.
func createRetryableTicket(env *systest.Env, to common.Address, callValue, gasLimit *big.Int, data []byte) *types.Receipt {
	env.L2.Info.GenerateAccount("Beneficiary")
	beneficiary := env.L2.Info.GetAddress("Beneficiary")
	l1opts := env.L1.TransactOpts("Faucet")
	l1opts.Value = arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12))
	l1tx, err := env.L1.DelayedInbox().CreateRetryableTicket(
		&l1opts,
		to,
		callValue,
		big.NewInt(1e16),
		beneficiary,
		beneficiary,
		gasLimit,
		big.NewInt(l2pricing.InitialBaseFeeWei*2),
		data,
	)
	env.Require(err, "CreateRetryableTicket")
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)
	env.L1.WaitForDelayBlocks()
	return env.L2.EnsureTxSucceeded(env.LookupL2Tx(l1Receipt))
}

func testRunTransactionFeedManualRetryableRedeem(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()

	env.L2.Info.GenerateAccount("RetryDest")
	submission := createRetryableTicket(env, env.L2.Info.GetAddress("RetryDest"), big.NewInt(1e6), common.Big0, nil)

	arbRetryableTx, err := precompilesgen.NewArbRetryableTx(types.ArbRetryableTxAddress, env.L2.Client)
	env.Require(err)
	redeemerOpts := env.L2.TransactOpts("Owner")
	redeemTx, err := arbRetryableTx.Redeem(&redeemerOpts, submission.TxHash)
	env.Require(err)
	redeemReceipt := env.L2.EnsureTxSucceeded(redeemTx)

	retry := scheduledRetry(env, redeemReceipt)
	requireFeedMatchesReceipt(env, feed.awaitOne(redeemTx.Hash()), redeemReceipt)
	requireFeedMatchesReceipt(env, feed.awaitOne(retry.TxHash), retry)

	feed.requireExactly(map[common.Hash]int{
		submission.TxHash: 1,
		redeemTx.Hash():   1,
		retry.TxHash:      1,
	})
}

// registerTransactionFilterer registers a Filterer and a FundsRecipient through ArbOwner and returns
// the hashes of its txs. The ArbOS filtering precompiles need both to be fully wired.
func registerTransactionFilterer(env *systest.Env) []common.Hash {
	env.L2.Info.GenerateAccount("FundsRecipient")
	funding, _ := transferToNewAccount(env, "Filterer", big.NewInt(1e18))
	ownerOpts := env.L2.TransactOpts("Owner")
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	addFilterer, err := arbOwner.AddTransactionFilterer(&ownerOpts, env.L2.Info.GetAddress("Filterer"))
	env.Require(err)
	env.L2.EnsureTxSucceeded(addFilterer)
	setRecipient, err := arbOwner.SetFilteredFundsRecipient(&ownerOpts, env.L2.Info.GetAddress("FundsRecipient"))
	env.Require(err)
	env.L2.EnsureTxSucceeded(setRecipient)
	return []common.Hash{funding.Hash(), addFilterer.Hash(), setRecipient.Hash()}
}

func testRunTransactionFeedCascadingRedeemRollback(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()
	setupTxs := registerTransactionFilterer(env)

	redeemerFundingTx, _ := transferToNewAccount(env, "Redeemer", big.NewInt(1e18))

	// The retry calls the caller contract, which calls the target that the filter blocks.
	auth := env.L2.TransactOpts("Owner")
	callerAddr, callerDeployTx, _, err := localgen.DeployAddressFilterTest(&auth, env.L2.Client)
	env.Require(err)
	env.L2.EnsureTxSucceeded(callerDeployTx)
	targetAddr, targetDeployTx, _, err := localgen.DeployAddressFilterTest(&auth, env.L2.Client)
	env.Require(err)
	env.L2.EnsureTxSucceeded(targetDeployTx)
	callerABI, err := localgen.AddressFilterTestMetaData.GetAbi()
	env.Require(err)
	retryData, err := callerABI.Pack("callTarget", targetAddr)
	env.Require(err)

	submission := createRetryableTicket(env, callerAddr, common.Big0, common.Big0, retryData)
	ticketId := submission.TxHash

	env.L2.SetFilteredAddresses(targetAddr)

	arbRetryable, err := precompilesgen.NewArbRetryableTx(types.ArbRetryableTxAddress, env.L2.Client)
	env.Require(err)
	redeemOpts := env.L2.TransactOpts("Redeemer")
	redeemOpts.NoSend = true
	signedRedeemTx, err := arbRetryable.Redeem(&redeemOpts, ticketId)
	env.Require(err)
	env.ErrorContains(env.L2.Client.SendTransaction(env.Ctx, signedRedeemTx), "cascading redeem filtered")

	// The check fails if the feed broadcast the rejected redeem, which want leaves out.
	want := map[common.Hash]int{
		redeemerFundingTx.Hash(): 1,
		callerDeployTx.Hash():    1,
		targetDeployTx.Hash():    1,
		submission.TxHash:        1,
	}
	for _, h := range setupTxs {
		want[h] = 1
	}
	feed.requireExactly(want)

	_, err = arbRetryable.GetTimeout(&bind.CallOpts{Context: env.Ctx}, ticketId)
	env.Require(err, "retryable ticket should survive the rolled-back redeem")
}

func testRunTransactionFeedDisabled(env *systest.Env) {
	env.True(env.L2.ExecNode.TransactionFeedServer == nil, "TransactionFeedServer should be nil when TransactionFeed.Enable is false")
}

func testRunTransactionFeedMultipleSubscribers(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()
	second := openFeedClient(env)
	defer second.close()
	waitForFeedClients(env, 2)

	tx, _ := transferToNewAccount(env, "User2", big.NewInt(1e12))

	m1 := feed.awaitOne(tx.Hash())
	m2 := second.awaitOne(tx.Hash())
	env.Equal(m1.Transaction.BlockNumber, m2.Transaction.BlockNumber, "subscribers disagree on block number")

	feed.requireExactly(map[common.Hash]int{tx.Hash(): 1})
	second.requireNoError()
}

func testRunTransactionFeedDynamicFeeTx(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()

	tx, receipt := transferToNewAccount(env, "DynamicRecipient", big.NewInt(1e12))
	env.Equal(uint8(types.DynamicFeeTxType), tx.Type(), "TransferBalance tx type")

	m := feed.awaitOne(tx.Hash())
	requireFeedMatchesReceipt(env, m, receipt)
	env.Equal(uint8(types.DynamicFeeTxType), requireRawTx(env, m, tx).Type(), "raw_tx type")

	feed.requireExactly(map[common.Hash]int{tx.Hash(): 1})
}

// testRunTransactionFeedEffectiveGasPriceWithTips checks the feed's effective gas price against the
// receipt's: base fee plus tip while tips are collected, and the base fee alone once collection stops.
func testRunTransactionFeedEffectiveGasPriceWithTips(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()
	startTips := setCollectTips(env, true)

	const tip = 1e9
	sendTippedTransfer := func() *types.Receipt {
		tx := signBidTx(env, "Faucet", tip, pgaBidOptions{})
		env.L2.SendTx(tx)
		return env.L2.EnsureTxSucceeded(tx)
	}
	requireFeedPrice := func(receipt *types.Receipt) *transactionfeed.TransactionFeedMessage {
		m := feed.awaitOne(receipt.TxHash)
		env.Equal(hexutil.EncodeBig(receipt.EffectiveGasPrice), m.Transaction.Receipt.EffectiveGasPrice,
			"effective_gas_price of tx %v", receipt.TxHash)
		return m
	}

	tipped := sendTippedTransfer()
	m := requireFeedPrice(tipped)
	feedPrice, err := hexutil.DecodeBig(m.Transaction.Receipt.EffectiveGasPrice)
	env.Require(err)
	feedBaseFee, err := hexutil.DecodeBig(m.Transaction.Receipt.BaseFee)
	env.Require(err)
	env.EqualBig(new(big.Int).Add(feedBaseFee, big.NewInt(tip)), feedPrice, "effective_gas_price with tips collected")

	// In this scenario, the PGA orderer closes every round of the block, numbered from 1.
	var pgaRounds []uint64
	for round := range uint64(pgaRoundsPerBlock) {
		pgaRounds = append(pgaRounds, round+1)
	}
	tippedBlock := tipped.BlockNumber.Uint64()
	ends := feed.awaitRoundEnds(tippedBlock, len(pgaRounds))
	env.True(ends[len(ends)-1].TimestampMs >= m.TimestampMs,
		"RoundEnd timestamp %d is earlier than its tx's, %d", ends[len(ends)-1].TimestampMs, m.TimestampMs)
	feed.requireBlockRounds(tippedBlock, pgaRounds...)

	stopTips := setCollectTips(env, false)
	requireFeedPrice(stopTips)

	untipped := sendTippedTransfer()
	m = requireFeedPrice(untipped)
	env.Equal(m.Transaction.Receipt.BaseFee, m.Transaction.Receipt.EffectiveGasPrice, "effective_gas_price with tips dropped")

	feed.requireExactly(map[common.Hash]int{
		startTips.TxHash: 1,
		tipped.TxHash:    1,
		stopTips.TxHash:  1,
		untipped.TxHash:  1,
	})
}

func testRunTransactionFeedSlowConsumerEviction(env *systest.Env) {
	// The stalled client never reads, which fills its buffer.
	stalledConn := dialTransactionFeed(env)
	defer stalledConn.Close()
	waitForFeedClients(env, 1)

	slowCounter := metrics.GetOrRegisterCounter("arb/transactionfeed/clients/disconnected/slow", nil)
	startSlow := slowCounter.Snapshot().Count()

	msg := &transactionfeed.TransactionFeedMessage{
		Envelope: transactionfeed.Envelope{
			Version: transactionfeed.MessageV2,
			Kind:    transactionfeed.MessageKindTransaction,
		},
		Transaction: transactionfeed.IncludedTransaction{
			RawTx:  "0x" + strings.Repeat("ab", 4096),
			TxHash: "0x" + strings.Repeat("00", 32),
		},
	}
	server := feedServer(env)
	// The socket buffers can absorb a whole burst before the server's writer blocks.
	env.WaitFor("the slow-client disconnect counter to advance", func() bool {
		for range 100 {
			server.BroadcastTransaction(msg)
		}
		return slowCounter.Snapshot().Count() > startSlow
	})
	waitForFeedClients(env, 0)
}

func testRunTransactionFeedAbruptDisconnect(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()

	tx, _ := transferToNewAccount(env, "AbruptRecv", big.NewInt(1e12))
	feed.requireExactly(map[common.Hash]int{tx.Hash(): 1})

	feed.close()
	waitForFeedClients(env, 0)
}

func testRunTransactionFeedStopAndWaitWithClients(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()
	conn2 := dialTransactionFeed(env)
	defer conn2.Close()
	waitForFeedClients(env, 2)

	tx, _ := transferToNewAccount(env, "PreStopRecv", big.NewInt(1e12))
	feed.requireExactly(map[common.Hash]int{tx.Hash(): 1})

	server := feedServer(env)
	env.L2.Stop()
	env.Zero(server.ClientCount(), "clients left after the node's StopAndWait")
}

func testRunTransactionFeedDelayedSequencerBroadcast(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()

	// A nonzero gas limit runs the auto-redeem in the submission's delayed-sequencing block. The feed
	// then gets both txs from the delayed path.
	env.L2.Info.GenerateAccount("DelayedDest")
	submission := createRetryableTicket(env, env.L2.Info.GetAddress("DelayedDest"), big.NewInt(1e6), big.NewInt(1_000_000), nil)
	requireFeedMatchesReceipt(env, feed.awaitOne(submission.TxHash), submission)

	retry := scheduledRetry(env, submission)
	requireFeedMatchesReceipt(env, feed.awaitOne(retry.TxHash), retry)

	feed.awaitOne(blockInternalTxHash(env, submission.BlockNumber))
	feed.awaitRoundEnd(submission.BlockNumber.Uint64())
	feed.requireBlockRounds(submission.BlockNumber.Uint64(), 0)
	feed.requireExactly(map[common.Hash]int{
		submission.TxHash: 1,
		retry.TxHash:      1,
	})
}

func testRunTransactionFeedReorgRebroadcast(env *systest.Env) {
	feed := startFeedClient(env)
	defer feed.close()

	tx, receipt := transferToNewAccount(env, "ReorgRecv", big.NewInt(1e12))
	blockNumber := receipt.BlockNumber.Uint64()
	first := feed.awaitOne(tx.Hash())
	feed.awaitRoundEnd(blockNumber)

	headIdx, err := env.L2.ExecNode.ExecEngine.HeadMessageIndex()
	env.Require(err)
	env.True(headIdx > 0, "head message index is 0, so there is nothing to reorg")

	// Resequencing the message the reorg removes broadcasts its tx and a RoundEnd a second time.
	env.Require(env.L2.Consensus.TxStreamer.ReorgAt(headIdx))
	second := feed.await(tx.Hash(), 2)[1]
	env.True(second.TimestampMs >= first.TimestampMs,
		"second broadcast timestamp %d is earlier than the first, %d", second.TimestampMs, first.TimestampMs)
	ends := feed.awaitRoundEnds(blockNumber, 2)
	env.Zero(ends[1].PGARound, "pga_round of the resequenced block's RoundEnd")
	env.True(ends[1].TimestampMs >= second.TimestampMs,
		"resequenced RoundEnd timestamp %d is earlier than its tx's, %d", ends[1].TimestampMs, second.TimestampMs)
	feed.requireBlockRounds(blockNumber, 0, 0)

	feed.requireExactly(map[common.Hash]int{tx.Hash(): 2})
}

func testRunTransactionFeedInactiveSequencer(env *systest.Env) {
	inactive := env.Follower()
	env.Require(inactive.ExecNode.ForwardTo(env.L2.Stack.HTTPEndpoint()), "ForwardTo")
	feed := startFeedClient(env)
	defer feed.close()
	inactiveFeed := startNodeFeedClient(env, inactive)
	defer inactiveFeed.close()

	env.L2.Info.GenerateAccount("User2")
	tx := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	inactive.SendTx(tx)
	env.L2.EnsureTxSucceeded(tx)

	env.L2.Info.GenerateAccount("DelayedDest")
	submission := createRetryableTicket(env, env.L2.Info.GetAddress("DelayedDest"), big.NewInt(1e6), big.NewInt(1_000_000), nil)
	retry := scheduledRetry(env, submission)

	feed.requireExactly(map[common.Hash]int{
		tx.Hash():         1,
		submission.TxHash: 1,
		retry.TxHash:      1,
	})
	env.WaitForFollowersSync()
	inactiveFeed.requireNone()
}
