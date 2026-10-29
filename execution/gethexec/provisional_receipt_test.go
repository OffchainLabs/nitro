// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"bytes"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos"
)

func TestMarshalProvisionalReceiptIsolatesLiveBlockState(t *testing.T) {
	liveHeader := &types.Header{Number: big.NewInt(5), Time: 1, GasUsed: 21}
	tx := types.NewTx(&types.LegacyTx{Nonce: 1, Gas: 21000, To: &common.Address{1}})
	live := &types.Receipt{
		Status:            types.ReceiptStatusSuccessful,
		GasUsed:           21,
		GasUsedForL1:      3,
		PostState:         []byte{7},
		EffectiveGasPrice: big.NewInt(7),
		Logs: []*types.Log{{
			Address: common.HexToAddress("0x02"),
			Topics:  []common.Hash{common.HexToHash("0x03")},
			Data:    []byte{1, 2, 3},
		}, nil, {Topics: []common.Hash{}}}, // a LOG0: the EVM gives it an empty topic list
	}
	got := marshalProvisionalReceipt(&arbos.TxExecution{Header: liveHeader, Tx: tx, Receipt: live}, params.TestChainConfig)
	before, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}

	// Everything the block builder touches after execution.
	liveHeader.GasUsed = 99
	liveHeader.Root = common.HexToHash("0xaa")
	live.BlockHash = common.HexToHash("0xff")
	live.Logs[0].BlockHash = common.HexToHash("0xff")
	live.Logs[0].Data[0] = 9
	live.Logs[0].Topics[0] = common.HexToHash("0xee")
	live.PostState[0] = 8
	live.EffectiveGasPrice.SetInt64(99)

	after, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("live block state leaked into the marshalled receipt:\nbefore %s\nafter  %s", before, after)
	}
	for _, want := range []string{`"data":"0x010203"`, common.HexToHash("0x03").Hex(), `"root":"0x07"`, `"effectiveGasPrice":"0x7"`, `"gasUsed":"0x15"`, `"gasUsedForL1":"0x3"`} {
		if !bytes.Contains(before, []byte(want)) {
			t.Errorf("marshalled receipt %s lacks %s", before, want)
		}
	}
	// The block hash does not exist yet: zero at the top level and in every log, despite the
	// live receipt's 0xff.
	var decoded struct {
		BlockHash *common.Hash `json:"blockHash"`
		Logs      []struct {
			BlockHash *common.Hash `json:"blockHash"`
		} `json:"logs"`
	}
	if err := json.Unmarshal(before, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.BlockHash == nil || *decoded.BlockHash != (common.Hash{}) {
		t.Errorf("receipt blockHash %v, want the zero hash", decoded.BlockHash)
	}
	if len(decoded.Logs) != 2 {
		t.Fatalf("got %d logs, want 2", len(decoded.Logs))
	}
	for i, l := range decoded.Logs {
		if l.BlockHash == nil || *l.BlockHash != (common.Hash{}) {
			t.Errorf("log %d blockHash %v, want the zero hash", i, l.BlockHash)
		}
	}
	// Clients reject a log whose topics encode as null.
	if !bytes.Contains(before, []byte(`"topics":[]`)) {
		t.Errorf("LOG0 encodes as %s, want \"topics\":[]", before)
	}
}
