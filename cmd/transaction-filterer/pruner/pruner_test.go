// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package pruner

import (
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
)

func TestNewOptions(t *testing.T) {
	validClient := &ethclient.Client{}
	validBridge := &arbnode.DelayedBridge{}
	validConfig := Config{
		Enable:               true,
		PollInterval:         time.Second,
		ParentBlockChunkSize: 100,
	}
	type args struct {
		cfg          Config
		chainId      *big.Int
		parentClient *ethclient.Client
		childClient  *ethclient.Client
		bridge       *arbnode.DelayedBridge
	}
	base := args{
		cfg:          validConfig,
		chainId:      big.NewInt(1),
		parentClient: validClient,
		childClient:  validClient,
		bridge:       validBridge,
	}
	withMod := func(mod func(*args)) args {
		a := base
		mod(&a)
		return a
	}

	cases := []struct {
		name    string
		args    args
		wantErr string
	}{
		{"disabled", args{cfg: Config{Enable: false}}, ""},
		{"zero poll interval", withMod(func(a *args) { a.cfg.PollInterval = 0 }), "poll-interval"},
		{"zero chunk size", withMod(func(a *args) { a.cfg.ParentBlockChunkSize = 0 }), "parent-block-chunk-size"},
		{"only start-parent-block set", withMod(func(a *args) { a.cfg.StartParentBlock = 100 }), "must both be zero or both non-zero"},
		{"only start-delayed-msg-idx set", withMod(func(a *args) { a.cfg.StartDelayedMsgIdx = 5 }), "must both be zero or both non-zero"},
		{"both start fields set", withMod(func(a *args) { a.cfg.StartParentBlock = 100; a.cfg.StartDelayedMsgIdx = 5 }), ""},
		{"nil chain id", withMod(func(a *args) { a.chainId = nil }), "chain ID"},
		{"nil parent client", withMod(func(a *args) { a.parentClient = nil }), "parent chain client"},
		{"nil child client", withMod(func(a *args) { a.childClient = nil }), "child chain client"},
		{"nil bridge", withMod(func(a *args) { a.bridge = nil }), "delayed bridge"},
		{"all valid", base, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewOptions(tc.args.cfg, tc.args.chainId, tc.args.parentClient, tc.args.childClient, tc.args.bridge)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestCanProcessDelayedMsg(t *testing.T) {
	cases := []struct {
		name                  string
		delayedMsgIdx         uint64
		sequencedDelayedCount uint64
		want                  bool
	}{
		{"idx 0, count 0", 0, 0, false},
		{"idx 0, count 1", 0, 1, true},
		{"idx 1, count 1", 1, 1, false},
		{"idx 1, count 2", 1, 2, true},
		{"idx 5, count 10", 5, 10, true},
		{"idx 10, count 10", 10, 10, false},
		{"idx 11, count 10", 11, 10, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := canProcessDelayedMsg(tc.delayedMsgIdx, tc.sequencedDelayedCount)
			if got != tc.want {
				t.Fatalf("canProcessDelayedMsg(%d, %d) = %v, want %v", tc.delayedMsgIdx, tc.sequencedDelayedCount, got, tc.want)
			}
		})
	}
}

func TestDelayedTxHashes(t *testing.T) {
	requestId := common.BigToHash(big.NewInt(3))
	cases := []struct {
		name    string
		msg     *arbostypes.L1IncomingMessage
		wantErr bool
	}{
		{"junk l2 message yields empty block", &arbostypes.L1IncomingMessage{
			Header: &arbostypes.L1IncomingMessageHeader{Kind: arbostypes.L1MessageType_L2Message, RequestId: &requestId, L1BaseFee: big.NewInt(0)},
			L2msg:  []byte{0xff, 1, 2, 3},
		}, false},
		{"end of block", &arbostypes.L1IncomingMessage{
			Header: &arbostypes.L1IncomingMessageHeader{Kind: arbostypes.L1MessageType_EndOfBlock, RequestId: &requestId},
		}, false},
		{"internal kind skipped", &arbostypes.L1IncomingMessage{
			Header: &arbostypes.L1IncomingMessageHeader{Kind: arbostypes.L1MessageType_BatchPostingReport},
		}, false},
		{"retryable without request id cannot advance", &arbostypes.L1IncomingMessage{
			Header: &arbostypes.L1IncomingMessageHeader{Kind: arbostypes.L1MessageType_SubmitRetryable},
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hashes, err := delayedTxHashes(tc.msg, big.NewInt(1))
			if (err != nil) != tc.wantErr {
				t.Fatalf("delayedTxHashes() error = %v, wantErr %v", err, tc.wantErr)
			}
			if len(hashes) != 0 {
				t.Fatalf("expected no hashes, got %d", len(hashes))
			}
		})
	}
}
