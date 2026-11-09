// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// A follower gets neither the sequencer's feed nor its batches, so with tx-sync-forward it can
// answer eth_sendRawTransactionSync only by forwarding the call.
func init() {
	systest.Test(testRunSendRawTransactionSyncForwardReturnsSequencerReceipt, noBatchPoster, systest.WithRPCEndpoints(),
		txSyncForward, systest.WithL1(), forwardingFollower(true))
	systest.Test(testRunSendRawTransactionSyncForwardRelaysSequencerError, noBatchPoster, systest.WithRPCEndpoints(),
		txSyncForward, systest.WithL1(), forwardingFollower(true))
	systest.Test(testRunSendRawTransactionSyncForwardRelaysSequencerTimeout, noBatchPoster, systest.WithRPCEndpoints(),
		txSyncForward, systest.WithL1(), forwardingFollower(true))
	systest.Test(testRunSendRawTransactionSyncWithoutForwardWaitsForLocalBlock, noBatchPoster, systest.WithRPCEndpoints(),
		systest.WithL1(), forwardingFollower(false))
	systest.Test(testRunSendRawTransactionSyncForwardFromStandbySequencer, noBatchPoster, systest.WithRPCEndpoints(), systest.WithoutChainOwner(),
		txSyncForward, systest.WithL1(), systest.WithFollower(systest.Sequences()))
}

var txSyncForward = systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) { c.Exec.RPC.TxSyncForward = true })

func forwardingFollower(txSyncForward bool) systest.TestOption {
	return systest.WithFollower(systest.Config(func(c *systest.NodeConfig, env *systest.Env) {
		c.Exec.ForwardingTarget = env.L2.HTTPEndpoint()
		c.Exec.RPC.TxSyncForward = txSyncForward
		// Leave rejections to the sequencer, so its errors are what the follower relays.
		c.Exec.TxPreChecker.Strictness = gethexec.TxPreCheckerStrictnessNone
	}))
}

func testRunSendRawTransactionSyncForwardReturnsSequencerReceipt(env *systest.Env) {
	// The tx's block is the first on the new L1 block. Its header holds the parent's L1 block
	// number until the block is finalized, so the provisional receipt must not read it there.
	env.L1.AdvanceBlocks(1)
	l1Head, err := env.L1.Client.BlockNumber(env.Ctx)
	env.Require(err, "L1 head")
	seq := env.L2.Internals().Exec.Sequencer
	env.WaitFor(fmt.Sprintf("the sequencer to see L1 block %d", l1Head), func() bool { return seq.L1BlockNumberForTesting() >= l1Head })

	tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, common.Big0, nil)
	got, err := sendRawTransactionSync(env, env.Follower().Client, tx, 5000)
	env.Require(err, "forwarded eth_sendRawTransactionSync")
	env.Equal("true", string(got["provisional"]), "provisional marker")
	env.Equal(`"`+common.Hash{}.Hex()+`"`, string(got["blockHash"]), "provisional block hash")
	block := env.L2.Succeeds(tx, nil).BlockNumber
	env.True(l1BlockNumberAt(env, block) > l1BlockNumberAt(env, new(big.Int).Sub(block, common.Big1)),
		"the L1 block number did not advance in the tx's block %d", block)

	var want map[string]json.RawMessage
	env.Require(env.L2.Client.Client().CallContext(env.Ctx, &want, "eth_getTransactionReceipt", tx.Hash()), "sequencer receipt")
	delete(want, "blockHash")
	delete(got, "blockHash")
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

func testRunSendRawTransactionSyncForwardRelaysSequencerTimeout(env *systest.Env) {
	// A paused sequencer queues the tx but builds no block, so the submitter's timeout ends the
	// wait. The sequencer answers with the EIP-7966 code 4 error, and the follower must relay
	// it with the hash as its data.
	env.L2.Internals().Exec.Pause()
	tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, common.Big0, nil)
	_, err := sendRawTransactionSync(env, env.Follower().Client, tx, 500)
	var rpcErr rpc.Error
	var dataErr rpc.DataError
	env.True(errors.As(err, &rpcErr) && rpcErr.ErrorCode() == 4 && errors.As(err, &dataErr) && dataErr.ErrorData() == tx.Hash().Hex(),
		"expected the relayed code 4 Sync timeout for %s, got %v", tx.Hash(), err)

	// Only the wait ended: the tx stayed queued, so it lands once sequencing resumes, without a resend.
	env.L2.Internals().Exec.Activate()
	env.L2.Succeeds(tx, nil)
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
	env.L2.Internals().Exec.Pause()
	env.Require(env.L2.Internals().Exec.ForwardTo(env.Follower().HTTPEndpoint()), "ForwardTo")

	tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, common.Big0, nil)
	got, err := sendRawTransactionSync(env, env.L2.Client, tx, 5000)
	env.Require(err, "eth_sendRawTransactionSync on the standby sequencer")
	env.Equal(`"`+tx.Hash().Hex()+`"`, string(got["transactionHash"]), "relayed receipt")
	env.Follower().Succeeds(tx, nil)
	env.L2.RequireNoReceipt(tx)
}

func l1BlockNumberAt(env *systest.Env, block *big.Int) uint64 {
	header, err := env.L2.Client.HeaderByNumber(env.Ctx, block)
	env.Require(err, "L2 header %d", block)
	return types.DeserializeHeaderExtraInformation(header).L1BlockNumber
}

func sendRawTransactionSync(env *systest.Env, client *ethclient.Client, tx *types.Transaction, timeoutMs uint64) (map[string]json.RawMessage, error) {
	raw, err := tx.MarshalBinary()
	env.Require(err)
	var receipt map[string]json.RawMessage
	err = client.Client().CallContext(env.Ctx, &receipt, "eth_sendRawTransactionSync", hexutil.Bytes(raw), timeoutMs)
	return receipt, err
}
