// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/ethereum/go-ethereum/arbitrum_types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// With tx-sync-forward the live sequencer answers eth_sendRawTransactionSync as soon as the tx
// has executed, with a provisional receipt; a follower forwards to the sequencer and gets
// neither its feed nor its batches, so it can answer only by forwarding the call.
func init() {
	systest.Test(testRunPublishTransactionCompletionWithReceipt, noBatchPoster, systest.WithRPCEndpoints())
	systest.Test(testRunSendRawTransactionSyncForwardReturnsSequencerReceipt, noBatchPoster, systest.WithRPCEndpoints(),
		txSyncForward, forwardingFollower(true))
	systest.Test(testRunSendRawTransactionSyncForwardRelaysSequencerError, noBatchPoster, systest.WithRPCEndpoints(),
		txSyncForward, forwardingFollower(true))
	systest.Test(testRunSendRawTransactionSyncWithoutForwardWaitsForLocalBlock, noBatchPoster, systest.WithRPCEndpoints(),
		forwardingFollower(false))
	systest.Test(testRunSendRawTransactionSyncForwardFromStandbySequencer, noBatchPoster, systest.WithRPCEndpoints(), systest.WithoutChainOwner(),
		txSyncForward, systest.WithMultiNode(systest.FollowerSequences()))
}

var txSyncForward = systest.WithExecConfigOverride(func(c *gethexec.Config) { c.RPC.TxSyncForward = true })

func forwardingFollower(txSyncForward bool) systest.TestOption {
	return systest.WithMultiNode(systest.FollowerExecConfig(func(c *gethexec.Config, env *systest.Env) {
		c.ForwardingTarget = env.L2.Stack.HTTPEndpoint()
		c.RPC.TxSyncForward = txSyncForward
		// Leave rejections to the sequencer, so its errors are what the follower relays.
		c.TxPreChecker.Strictness = gethexec.TxPreCheckerStrictnessNone
	}))
}

// WaitForCompletionWithReceipt answers with the final receipt the chain already holds.
func testRunPublishTransactionCompletionWithReceipt(env *systest.Env) {
	prechecker, ok := env.L2.ExecNode.TxPublisher.(*gethexec.TxPreChecker)
	env.True(ok, "tx publisher is %T, want the pre-checker", env.L2.ExecNode.TxPublisher)
	sequencer, ok := prechecker.TransactionPublisher.(*gethexec.Sequencer)
	env.True(ok, "pre-checked publisher is %T, want the sequencer", prechecker.TransactionPublisher)

	tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, common.Big0, nil)
	got, err := sequencer.PublishTransaction(env.Ctx, tx, arbitrum_types.PublishTxnRequestParams{
		Timeout:  5 * time.Second,
		WaitMode: arbitrum_types.WaitForCompletionWithReceipt,
	})
	env.Require(err, "PublishTransaction in completion-with-receipt mode")
	env.NotNil(got, "completion-with-receipt mode returns a receipt")
	_, provisional := got["provisional"]
	env.True(!provisional, "final receipt marked provisional: %v", got["provisional"])
	final := env.L2.Succeeds(tx, nil)
	env.Equal(final.BlockHash, got["blockHash"], "block hash vs eth_getTransactionReceipt")
	env.Equal(tx.Hash(), got["transactionHash"], "receipt tx hash")
}

// The follower relays the sequencer's provisional receipt: the same receipt the sequencer
// later serves, minus the block hash it did not have yet, plus the provisional marker.
func testRunSendRawTransactionSyncForwardReturnsSequencerReceipt(env *systest.Env) {
	tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, common.Big0, nil)
	got, err := sendRawTransactionSync(env, env.Follower().Client, tx, 5000)
	env.Require(err, "forwarded eth_sendRawTransactionSync")
	env.Equal("true", string(got["provisional"]), "provisional marker")
	env.L2.Succeeds(tx, nil)

	var want map[string]json.RawMessage
	env.Require(env.L2.Client.Client().CallContext(env.Ctx, &want, "eth_getTransactionReceipt", tx.Hash()), "sequencer receipt")
	delete(want, "blockHash")
	for _, provisionalOnly := range []string{"provisional", "timeboosted", "pgaRound"} {
		delete(got, provisionalOnly)
	}
	delete(want, "timeboosted")
	gotJSON, err := json.Marshal(got)
	env.Require(err)
	wantJSON, err := json.Marshal(want)
	env.Require(err)
	env.Equal(string(wantJSON), string(gotJSON), "forwarded receipt")
	env.Follower().RequireNoReceipt(tx)
}

func testRunSendRawTransactionSyncForwardRelaysSequencerError(env *systest.Env) {
	tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, common.Big0, nil)
	env.L2.Send(tx)

	// Replaying the tx: the sequencer rejects it, and the follower must relay that answer.
	_, seqErr := sendRawTransactionSync(env, env.L2.Client, tx, 5000)
	_, fwdErr := sendRawTransactionSync(env, env.Follower().Client, tx, 5000)
	var seqRPCErr, fwdRPCErr rpc.Error
	env.True(errors.As(seqErr, &seqRPCErr) && errors.As(fwdErr, &fwdRPCErr),
		"expected JSON-RPC errors, got sequencer %v, follower %v", seqErr, fwdErr)
	env.Equal(seqRPCErr.ErrorCode(), fwdRPCErr.ErrorCode(), "relayed error code")
	env.Equal(seqRPCErr.Error(), fwdRPCErr.Error(), "relayed error message")
}

func testRunSendRawTransactionSyncWithoutForwardWaitsForLocalBlock(env *systest.Env) {
	tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, common.Big0, nil)
	_, err := sendRawTransactionSync(env, env.Follower().Client, tx, 500)
	// The follower never sees the block, so the local wait ends in the code 4 Sync timeout.
	var rpcErr rpc.Error
	var dataErr rpc.DataError
	env.True(errors.As(err, &rpcErr) && rpcErr.ErrorCode() == 4 && errors.As(err, &dataErr) && dataErr.ErrorData() == tx.Hash().Hex(),
		"expected the code 4 Sync timeout for %s, got %v", tx.Hash(), err)
	env.L2.Succeeds(tx, nil)
}

func testRunSendRawTransactionSyncForwardFromStandbySequencer(env *systest.Env) {
	env.L2.ExecNode.Pause()
	env.Require(env.L2.ExecNode.ForwardTo(env.Follower().Stack.HTTPEndpoint()), "ForwardTo")

	tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, common.Big0, nil)
	got, err := sendRawTransactionSync(env, env.L2.Client, tx, 5000)
	env.Require(err, "eth_sendRawTransactionSync on the standby sequencer")
	env.Equal(`"`+tx.Hash().Hex()+`"`, string(got["transactionHash"]), "relayed receipt")
	env.Follower().Succeeds(tx, nil)
	env.L2.RequireNoReceipt(tx)
}

func sendRawTransactionSync(env *systest.Env, client *ethclient.Client, tx *types.Transaction, timeoutMs uint64) (map[string]json.RawMessage, error) {
	raw, err := tx.MarshalBinary()
	env.Require(err)
	var receipt map[string]json.RawMessage
	err = client.Client().CallContext(env.Ctx, &receipt, "eth_sendRawTransactionSync", hexutil.Bytes(raw), timeoutMs)
	return receipt, err
}
