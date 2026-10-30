// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbnode

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

var testAccessListAddrs = AccessListOpts{
	SequencerInboxAddr: common.HexToAddress("0x1001"),
	BridgeAddr:         common.HexToAddress("0x1002"),
	DataPosterAddr:     common.HexToAddress("0x1003"),
}

func TestBatchPosterAccessListRereadsConfig(t *testing.T) {
	cfg := DefaultBatchPosterConfig
	accessList := newBatchPosterAccessList(
		// Like a reload, each call returns a new copy. A function that keeps an old config fails this test.
		func() *BatchPosterConfig { c := cfg; return &c },
		func() bool { return false },
		testAccessListAddrs,
	)

	// The steps run in order on one accessList, because each checks a change from the step before.
	for _, step := range []struct {
		name           string
		useAccessLists bool
		gasRefunder    common.Address
	}{
		{name: "on", useAccessLists: true},
		{name: "off", useAccessLists: false},
		{name: "back on", useAccessLists: true},
		{name: "gas refunder set", useAccessLists: true, gasRefunder: common.HexToAddress("0x2001")},
		{name: "gas refunder changed", useAccessLists: true, gasRefunder: common.HexToAddress("0x2002")},
	} {
		cfg.UseAccessLists = step.useAccessLists
		cfg.gasRefunder = step.gasRefunder

		var want types.AccessList
		if step.useAccessLists {
			opts := testAccessListAddrs
			opts.GasRefunderAddr = step.gasRefunder
			opts.SequencerInboxAccs = 5
			opts.AfterDelayedMessagesRead = 3
			want = AccessList(&opts)
		}
		require.Equal(t, want, accessList(5, 3), step.name)
	}
}

func TestBatchPosterAccessListSkipsArbitrumParentChain(t *testing.T) {
	cfg := DefaultBatchPosterConfig
	cfg.UseAccessLists = true
	accessList := newBatchPosterAccessList(
		func() *BatchPosterConfig { return &cfg },
		func() bool { return true },
		testAccessListAddrs,
	)
	require.Nil(t, accessList(5, 3))
}
