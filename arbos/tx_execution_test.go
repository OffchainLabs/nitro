// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"bytes"
	"encoding/json"
	"math/big"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestSnapshotIsolatesLiveBlockState(t *testing.T) {
	liveHeader := &types.Header{Number: big.NewInt(5), GasUsed: 21}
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
	snap := TxExecution{Header: liveHeader, Receipt: live}.Snapshot()
	cp := snap.Receipt
	same := func(a, b any) bool { return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer() }
	if same(cp, live) || same(cp.Logs[0], live.Logs[0]) || same(snap.Header, liveHeader) {
		t.Fatal("snapshot shares memory with the live block state")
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

	if cp.BlockHash != (common.Hash{}) || cp.Logs[0].BlockHash != (common.Hash{}) {
		t.Error("block hash mutation leaked into the copy")
	}
	if cp.Logs[0].Data[0] != 1 || cp.Logs[0].Topics[0] != common.HexToHash("0x03") {
		t.Error("log mutation leaked into the copy")
	}
	if cp.PostState[0] != 7 || cp.EffectiveGasPrice.Int64() != 7 {
		t.Error("post state or price mutation leaked into the copy")
	}
	if cp.GasUsed != 21 || cp.GasUsedForL1 != 3 || cp.Logs[1] != nil {
		t.Errorf("copied fields = %+v, want the originals", cp)
	}
	// Clients reject a log whose topics encode as null.
	enc, err := json.Marshal(cp.Logs[2])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(enc, []byte(`"topics":[]`)) {
		t.Errorf("copied LOG0 encodes as %s, want \"topics\":[]", enc)
	}
	if snap.Header.GasUsed != 21 || snap.Header.Root != (common.Hash{}) || snap.Header.Number.Int64() != 5 {
		t.Errorf("snapshot header = %+v, want the values before the block was finished", snap.Header)
	}
}

func TestCopyReceiptNil(t *testing.T) {
	if copyReceipt(nil) != nil {
		t.Fatal("copyReceipt(nil) != nil")
	}
}
