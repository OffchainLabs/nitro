// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package transactionfeed

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
)

func TestBuildFeedMessageNilInputs(t *testing.T) {
	tx := types.NewTx(&types.DynamicFeeTx{})
	header := &types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(1)}
	headerNoBaseFee := &types.Header{Number: big.NewInt(1)}
	receipt := &types.Receipt{}

	tests := []struct {
		name    string
		header  *types.Header
		tx      *types.Transaction
		receipt *types.Receipt
		wantErr string
	}{
		{"nil tx", header, nil, receipt, "nil transaction"},
		{"nil header", nil, tx, receipt, "nil header"},
		{"header missing BaseFee", headerNoBaseFee, tx, receipt, "missing BaseFee"},
		{"nil receipt", header, tx, nil, "nil receipt"},
		{"receipt missing EffectiveGasPrice", header, tx, &types.Receipt{}, "missing EffectiveGasPrice"},
	}

	buildFailedStart := messageBuildFailedCounter.Snapshot().Count()

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := BuildFeedMessage(tc.header, tc.tx, tc.receipt, 0)
			if err == nil {
				t.Fatalf("expected error, got nil (msg=%v)", msg)
			}
			if msg != nil {
				t.Fatalf("expected nil message on error, got %v", msg)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}

	want := int64(len(tests))
	if delta := messageBuildFailedCounter.Snapshot().Count() - buildFailedStart; delta < want {
		t.Fatalf("buildfailed counter delta = %d, want >= %d", delta, want)
	}
}

func TestBuildFeedMessageHappyPath(t *testing.T) {
	tx := types.NewTx(&types.DynamicFeeTx{})
	header := &types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(1)}
	receipt := &types.Receipt{Status: types.ReceiptStatusSuccessful, EffectiveGasPrice: big.NewInt(1)}

	msg, err := BuildFeedMessage(header, tx, receipt, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msg == nil {
		t.Fatal("expected non-nil message")
	}
	if msg.Transaction.TxHash != tx.Hash().Hex() {
		t.Fatalf("tx hash mismatch: got %s want %s", msg.Transaction.TxHash, tx.Hash().Hex())
	}
	if msg.Transaction.BlockNumber != header.Number.Uint64() {
		t.Fatalf("block number mismatch: got %d want %d", msg.Transaction.BlockNumber, header.Number.Uint64())
	}
	if msg.Version != MessageV2 || msg.Kind != MessageKindTransaction {
		t.Fatalf("envelope = (version %d, kind %q), want (%d, %q)", msg.Version, msg.Kind, MessageV2, MessageKindTransaction)
	}
	encoded, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("unexpected error marshalling message to JSON: %v", err)
	}
	wantPrefix := fmt.Sprintf(`{"version":2,"kind":"Transaction","timestamp_ms":%d,"transaction":{`, msg.TimestampMs)
	if !strings.HasPrefix(string(encoded), wantPrefix) {
		t.Fatalf("JSON = %s, want prefix %s", encoded, wantPrefix)
	}
}

func TestBuildRoundEndMessage(t *testing.T) {
	for _, tc := range []struct {
		pgaRound uint64
		want     string
	}{
		{0, `"version":2,"kind":"RoundEnd","timestamp_ms":%d,"block_number":7`},
		{3, `"version":2,"kind":"RoundEnd","timestamp_ms":%d,"pga_round":3,"block_number":7`},
	} {
		msg := BuildRoundEndMessage(7, tc.pgaRound)
		encoded, err := json.Marshal(msg)
		if err != nil {
			t.Fatalf("unexpected error marshalling message to JSON: %v", err)
		}
		want := "{" + fmt.Sprintf(tc.want, msg.TimestampMs) + "}"
		if string(encoded) != want {
			t.Fatalf("pga_round %d: JSON = %s, want %s", tc.pgaRound, encoded, want)
		}
	}
}

func TestBuildFeedMessagePGARoundHandling(t *testing.T) {
	tx := types.NewTx(&types.DynamicFeeTx{})
	header := &types.Header{Number: big.NewInt(1), BaseFee: big.NewInt(1)}
	receipt := &types.Receipt{Status: types.ReceiptStatusSuccessful, EffectiveGasPrice: big.NewInt(1)}

	for pgaRound, expected := range []bool{false, true} {
		// #nosec G115
		msg, err := BuildFeedMessage(header, tx, receipt, uint64(pgaRound))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		encoded, err := json.Marshal(msg)
		if err != nil {
			t.Fatalf("unexpected error marshalling message to JSON: %v", err)
		}

		if got := strings.Contains(string(encoded), "pga_round"); got != expected {
			t.Fatalf("pga_round present = %v, want %v; JSON: %s", got, expected, encoded)
		}
	}
}
