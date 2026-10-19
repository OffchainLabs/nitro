// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbnode"
)

func TestSendRawTransactionSyncOnForwarder_ReturnsSequencerReceipt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	builder, forwarder := buildSyncForwarder(t, ctx, true)

	tx := builder.L2Info.PrepareTx("Owner", "Owner", builder.L2Info.TransferGas, common.Big0, nil)
	got, err := sendRawTransactionSync(ctx, forwarder, tx, 5000)
	Require(t, err)

	var want map[string]json.RawMessage
	Require(t, builder.L2.Client.Client().CallContext(ctx, &want, "eth_getTransactionReceipt", tx.Hash()))
	gotJSON, err := json.Marshal(got)
	Require(t, err)
	wantJSON, err := json.Marshal(want)
	Require(t, err)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("forwarder returned %s, sequencer has %s", gotJSON, wantJSON)
	}
}

func TestSendRawTransactionSyncOnSequencer_ReturnsReceiptWithTxSyncViaPublisher(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	builder, _ := buildSyncForwarder(t, ctx, true)

	// The active sequencer sequences the tx through its publisher and waits for its own block.
	tx := builder.L2Info.PrepareTx("Owner", "Owner", builder.L2Info.TransferGas, common.Big0, nil)
	got, err := sendRawTransactionSync(ctx, builder.L2, tx, 5000)
	Require(t, err)
	if string(got["transactionHash"]) != `"`+tx.Hash().Hex()+`"` {
		t.Fatalf("unexpected receipt %v", got)
	}
}

func TestSendRawTransactionSyncOnForwarder_RelaysSequencerError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	builder, forwarder := buildSyncForwarder(t, ctx, true)

	tx := builder.L2Info.PrepareTx("Owner", "Owner", builder.L2Info.TransferGas, common.Big0, nil)
	Require(t, builder.L2.Client.SendTransaction(ctx, tx))
	_, err := builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)

	// The forwarder runs no prechecks in tests, so the replay is rejected by the sequencer.
	_, seqErr := sendRawTransactionSync(ctx, builder.L2, tx, 5000)
	_, fwdErr := sendRawTransactionSync(ctx, forwarder, tx, 5000)
	var seqRPCErr, fwdRPCErr rpc.Error
	if !errors.As(seqErr, &seqRPCErr) || !errors.As(fwdErr, &fwdRPCErr) {
		t.Fatalf("expected JSON-RPC errors, got sequencer %v, forwarder %v", seqErr, fwdErr)
	}
	if fwdRPCErr.ErrorCode() != seqRPCErr.ErrorCode() || fwdRPCErr.Error() != seqRPCErr.Error() {
		t.Fatalf("forwarder returned %d %q, sequencer %d %q", fwdRPCErr.ErrorCode(), fwdRPCErr, seqRPCErr.ErrorCode(), seqRPCErr)
	}
}

func TestSendRawTransactionSyncOnForwarder_WaitsForLocalBlockWhenNotForwarding(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	builder, forwarder := buildSyncForwarder(t, ctx, false)

	tx := builder.L2Info.PrepareTx("Owner", "Owner", builder.L2Info.TransferGas, common.Big0, nil)
	_, err := sendRawTransactionSync(ctx, forwarder, tx, 500)
	// The forwarder never gets the block, so today's handler times out while the sequencer has it.
	var rpcErr rpc.Error
	var dataErr rpc.DataError
	if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != 4 || !errors.As(err, &dataErr) || dataErr.ErrorData() != tx.Hash().Hex() {
		t.Fatalf("expected the code 4 Sync timeout for %s, got %v", tx.Hash(), err)
	}
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
}

// buildSyncForwarder starts a sequencer and a node that forwards to it over IPC. The forwarder
// gets neither the feed nor batches, so it can only answer a Sync call by asking the sequencer.
func buildSyncForwarder(t *testing.T, ctx context.Context, txSyncViaPublisher bool) (*NodeBuilder, *TestClient) {
	t.Helper()
	ipcPath := tmpPath(t, "test.ipc")
	builder := NewNodeBuilder(ctx).DefaultConfig(t, true)
	builder.l2StackConfig.IPCPath = ipcPath
	builder.nodeConfig.BatchPoster.Enable = false
	// The live sequencer then prechecks the forwarded call and leaves it to geth's local wait.
	builder.execConfig.RPC.TxSyncViaPublisher = txSyncViaPublisher
	cleanupSeq := builder.Build(t)
	t.Cleanup(cleanupSeq)

	nodeConfig := arbnode.ConfigDefaultL1Test()
	nodeConfig.Sequencer = false
	nodeConfig.DelayedSequencer.Enable = false
	nodeConfig.BatchPoster.Enable = false
	execConfig := builder.ExecConfigDefaultTest(t, false)
	execConfig.ForwardingTarget = ipcPath
	execConfig.RPC.TxSyncViaPublisher = txSyncViaPublisher
	forwarder, cleanupFwd := builder.Build2ndNode(t, &SecondNodeParams{nodeConfig: nodeConfig, execConfig: execConfig})
	t.Cleanup(cleanupFwd)
	return builder, forwarder
}

func sendRawTransactionSync(ctx context.Context, client *TestClient, tx *types.Transaction, timeoutMs uint64) (map[string]json.RawMessage, error) {
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, err
	}
	var receipt map[string]json.RawMessage
	err = client.Client.Client().CallContext(ctx, &receipt, "eth_sendRawTransactionSync", hexutil.Bytes(raw), timeoutMs)
	return receipt, err
}
