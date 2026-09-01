package gethexec

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
)

func TestTxForwarder_PublishTransaction_DoesNotLeakTargetOnConnectionFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	addr := deadTCPAddr(t)
	target := "http://" + addr + "/v3/deadbeefsecretkey"

	forwarder := NewForwarder([]string{target}, &DefaultSequencerForwarderConfig)
	forwarder.timeout = 2 * time.Second
	if err := forwarder.Initialize(ctx); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	defer forwarder.StopAndWait()

	tx := types.NewTx(&types.DynamicFeeTx{Nonce: 0, Gas: 21000})
	err := forwarder.PublishTransaction(ctx, tx, nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), addr) || strings.Contains(err.Error(), "deadbeefsecretkey") {
		t.Fatalf("forwarding target reached the submitter: %v", err)
	}
	const expected = "failed to publish transaction to any of the forwarding targets"
	if err.Error() != expected {
		t.Fatalf("expected %q, got %q", expected, err.Error())
	}
}

func deadTCPAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}