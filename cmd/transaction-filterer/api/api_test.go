// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package api

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/arbnode"
)

func startTestService(t *testing.T) *Service {
	t.Helper()
	service := NewService(nil, &bind.TransactOpts{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	service.Start(ctx)
	t.Cleanup(service.StopAndWait)
	return service
}

func TestFilterContextCancelledWhenQueueFull(t *testing.T) {
	service := NewService(nil, &bind.TransactOpts{}, nil)

	for range filterQueueSize {
		service.api.filterQueue <- common.Hash{}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := service.api.Filter(ctx, common.Hash{2})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

func TestUnfilterContextCancelledWhenQueueFull(t *testing.T) {
	service := NewService(nil, &bind.TransactOpts{}, nil)

	for range filterQueueSize {
		service.api.unfilterQueue <- common.Hash{}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := service.api.Unfilter(ctx, common.Hash{2})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

func TestFilterConsumesFromQueue(t *testing.T) {
	service := startTestService(t)

	const n = 5
	for i := range n {
		if err := service.api.Filter(context.Background(), common.BytesToHash([]byte{byte(i)})); err != nil {
			t.Fatal(err)
		}
	}

	timeout := time.After(5 * time.Second)
	for len(service.api.filterQueue) > 0 {
		select {
		case <-timeout:
			t.Fatal("timed out waiting for queue to drain")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestUnfilterConsumesFromQueue(t *testing.T) {
	service := startTestService(t)

	const n = 5
	for i := range n {
		if err := service.api.Unfilter(context.Background(), common.BytesToHash([]byte{byte(i)})); err != nil {
			t.Fatal(err)
		}
	}

	timeout := time.After(5 * time.Second)
	for len(service.api.unfilterQueue) > 0 {
		select {
		case <-timeout:
			t.Fatal("timed out waiting for queue to drain")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func newTestStack(t *testing.T) (*node.Node, *Service) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	txOpts, err := bind.NewKeyedTransactorWithChainID(key, big.NewInt(1))
	if err != nil {
		t.Fatal(err)
	}

	stackConfig := DefaultStackConfig
	stackConfig.HTTPHost = "127.0.0.1"
	stackConfig.HTTPPort = 0
	stack, service, err := NewStack(&stackConfig, txOpts, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := stack.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stack.Close() })
	return stack, service
}

func TestLiveness(t *testing.T) {
	stack, _ := newTestStack(t)

	resp, err := http.Get(stack.HTTPEndpoint() + "/liveness")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}
}

func TestReadiness(t *testing.T) {
	stack, _ := newTestStack(t)

	resp, err := http.Get(stack.HTTPEndpoint() + "/readiness")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}
}

func TestNewPruneOptions(t *testing.T) {
	validClient := &ethclient.Client{}
	validBridge := &arbnode.DelayedBridge{}
	validConfig := PruneConfig{
		Enable:               true,
		PollInterval:         time.Second,
		ParentBlockChunkSize: 100,
	}
	type args struct {
		cfg          PruneConfig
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
		{"disabled", args{cfg: PruneConfig{Enable: false}}, ""},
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
			_, err := NewPruneOptions(tc.args.cfg, tc.args.chainId, tc.args.parentClient, tc.args.childClient, tc.args.bridge)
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
