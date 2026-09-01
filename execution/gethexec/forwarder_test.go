package gethexec

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/timeboost"
)

func TestTxForwarder_PublishTransaction_FailsOverToNextTarget(t *testing.T) {
	assertFailsOverToNextTarget(t, publishTransaction())
}

func TestTxForwarder_PublishTransaction_ReturnsTargetRejectionWithoutFailover(t *testing.T) {
	assertReturnsTargetRejectionWithoutFailover(t, publishTransaction())
}

func TestTxForwarder_PublishTransaction_DoesNotLeakTargetWhenAllTargetsFail(t *testing.T) {
	assertDoesNotLeakTargetWhenAllTargetsFail(t, publishTransaction())
}

func TestTxForwarder_PublishExpressLaneTransaction_FailsOverToNextTarget(t *testing.T) {
	assertFailsOverToNextTarget(t, publishExpressLaneTransaction())
}

func TestTxForwarder_PublishExpressLaneTransaction_ReturnsTargetRejectionWithoutFailover(t *testing.T) {
	assertReturnsTargetRejectionWithoutFailover(t, publishExpressLaneTransaction())
}

func TestTxForwarder_PublishExpressLaneTransaction_DoesNotLeakTargetWhenAllTargetsFail(t *testing.T) {
	assertDoesNotLeakTargetWhenAllTargetsFail(t, publishExpressLaneTransaction())
}

func TestTxForwarder_PublishAuctionResolutionTransaction_FailsOverToNextTarget(t *testing.T) {
	assertFailsOverToNextTarget(t, publishAuctionResolutionTransaction())
}

func TestTxForwarder_PublishAuctionResolutionTransaction_ReturnsTargetRejectionWithoutFailover(t *testing.T) {
	assertReturnsTargetRejectionWithoutFailover(t, publishAuctionResolutionTransaction())
}

func TestTxForwarder_PublishAuctionResolutionTransaction_DoesNotLeakTargetWhenAllTargetsFail(t *testing.T) {
	assertDoesNotLeakTargetWhenAllTargetsFail(t, publishAuctionResolutionTransaction())
}

// A target that never answers as a JSON-RPC peer should be skipped in favor of the next one.
func assertFailsOverToNextTarget(t *testing.T, op publishOp) {
	t.Helper()
	for _, tc := range []struct {
		name          string
		brokenHandler http.HandlerFunc
	}{
		{
			name:          "connection refused",
			brokenHandler: nil,
		},
		{
			name:          "connection closed without a response",
			brokenHandler: closeConnection(t),
		},
		{
			name:          "response is not json",
			brokenHandler: respondWith(t, http.StatusOK, "<html>502 Bad Gateway</html>"),
		},
		{
			name:          "response is not a json-rpc message",
			brokenHandler: respondWith(t, http.StatusOK, `["not", "a", "response"]`),
		},
		{
			name:          "response is truncated",
			brokenHandler: respondWith(t, http.StatusOK, `{"jsonrpc":"2.0","id":1,"res`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			brokenTarget := "http://" + deadTCPAddr(t)
			if tc.brokenHandler != nil {
				brokenTarget = newTestServer(t, tc.brokenHandler).URL
			}
			healthy := newSequencerStub(t, sequencerAccepts)

			forwarder := newTestForwarder(t, ctx, brokenTarget, healthy.URL())

			if err := op.publish(ctx, forwarder); err != nil {
				t.Fatalf("expected the submission to reach the healthy target, got: %v", err)
			}
			if got := healthy.calls(); len(got) != 1 || got[0] != op.rpcMethod {
				t.Fatalf("healthy target received %v, want a single %v call", got, op.rpcMethod)
			}
		})
	}
}

// A valid error from a target should be returned
func assertReturnsTargetRejectionWithoutFailover(t *testing.T, op publishOp) {
	t.Helper()
	for _, rejection := range op.rejections {
		t.Run(rejection, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			rejecting := newSequencerStub(t, sequencerRejects(-32000, rejection))
			healthy := newSequencerStub(t, sequencerAccepts)

			forwarder := newTestForwarder(t, ctx, rejecting.URL(), healthy.URL())

			err := op.publish(ctx, forwarder)
			if err == nil {
				t.Fatal("expected an error")
			}
			if err.Error() != rejection {
				t.Fatalf("expected %q, got %q", rejection, err.Error())
			}
			if got := healthy.calls(); len(got) != 0 {
				t.Fatalf("rejected submission was offered to a further target: %v", got)
			}
		})
	}
}

// Once every target has failed, an error is returned without any URL details
func assertDoesNotLeakTargetWhenAllTargetsFail(t *testing.T, op publishOp) {
	t.Helper()
	const secret = "deadbeefsecretkey"
	for _, tc := range []struct {
		name           string
		timeout        time.Duration
		unusableTarget func(t *testing.T) string
	}{
		{
			name:           "connection refused",
			timeout:        2 * time.Second,
			unusableTarget: deadTCPAddr,
		},
		{
			name:           "no response before the timeout",
			timeout:        200 * time.Millisecond,
			unusableTarget: stallingAddr,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			addrs := []string{tc.unusableTarget(t), tc.unusableTarget(t)}
			var targets []string
			for _, addr := range addrs {
				targets = append(targets, "http://"+addr+"/v3/"+secret)
			}

			forwarder := newTestForwarder(t, ctx, targets...)
			forwarder.timeout = tc.timeout

			err := op.publish(ctx, forwarder)
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, addr := range addrs {
				if strings.Contains(err.Error(), addr) {
					t.Fatalf("forwarding target reached the submitter: %v", err)
				}
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("forwarding target credentials reached the submitter: %v", err)
			}
			const expected = "failed to publish transaction to any of the forwarding targets"
			if err.Error() != expected {
				t.Fatalf("expected %q, got %q", expected, err.Error())
			}
		})
	}
}

// publishOp is one of the forwarder's publish methods, paired with the JSON-RPC call it makes
// and the rejections a target answers it with.
type publishOp struct {
	rpcMethod  string
	rejections []string
	publish    func(ctx context.Context, forwarder *TxForwarder) error
}

func publishTransaction() publishOp {
	return publishOp{
		rpcMethod:  "eth_sendRawTransaction",
		rejections: []string{"nonce too low", "replacement transaction underpriced", "intrinsic gas too low"},
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			return forwarder.PublishTransaction(ctx, testTransaction(), nil)
		},
	}
}

func publishExpressLaneTransaction() publishOp {
	return publishOp{
		rpcMethod:  "timeboost_sendExpressLaneTransaction",
		rejections: []string{"NOT_EXPRESS_LANE_CONTROLLER", "SEQUENCE_NUMBER_TOO_LOW", "WRONG_CHAIN_ID"},
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			return forwarder.PublishExpressLaneTransaction(ctx, testExpressLaneSubmission())
		},
	}
}

func publishAuctionResolutionTransaction() publishOp {
	return publishOp{
		rpcMethod:  "auctioneer_submitAuctionResolutionTransaction",
		rejections: []string{"timeboost not enabled", "invalid auctioneer address", "transaction has no recipient"},
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			return forwarder.PublishAuctionResolutionTransaction(ctx, testTransaction())
		},
	}
}

func testTransaction() *types.Transaction {
	return types.NewTx(&types.DynamicFeeTx{Nonce: 0, Gas: 21000})
}

func testExpressLaneSubmission() *timeboost.ExpressLaneSubmission {
	return &timeboost.ExpressLaneSubmission{
		ChainId:        big.NewInt(412346),
		Round:          1,
		Transaction:    testTransaction(),
		SequenceNumber: 1,
		Signature:      make([]byte, 65),
	}
}

// Servers must be created before the forwarder that talks to them: cleanups run in reverse,
// so the forwarder closes its connections before the server waits for them.
func newTestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func newTestForwarder(t *testing.T, ctx context.Context, targets ...string) *TxForwarder {
	t.Helper()
	forwarder := NewForwarder(targets, &DefaultSequencerForwarderConfig)
	forwarder.timeout = 5 * time.Second
	if err := forwarder.Initialize(ctx); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	t.Cleanup(forwarder.StopAndWait)
	return forwarder
}

// sequencerStub answers JSON-RPC requests with a canned response and records their methods.
type sequencerStub struct {
	server *httptest.Server

	mutex    sync.Mutex
	received []string
}

type sequencerResponse func(id json.RawMessage) string

func newSequencerStub(t *testing.T, respond sequencerResponse) *sequencerStub {
	t.Helper()
	stub := &sequencerStub{}
	stub.server = newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("stub sequencer received an undecodable request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		stub.mutex.Lock()
		stub.received = append(stub.received, request.Method)
		stub.mutex.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(respond(request.ID))); err != nil {
			t.Errorf("stub sequencer failed to respond: %v", err)
		}
	})
	return stub
}

func (s *sequencerStub) URL() string { return s.server.URL }

// calls returns the JSON-RPC methods the stub has answered, in order.
func (s *sequencerStub) calls() []string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return append([]string(nil), s.received...)
}

func sequencerAccepts(id json.RawMessage) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":"0x%064x"}`, id, 1)
}

func sequencerRejects(code int, message string) sequencerResponse {
	return func(id json.RawMessage) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":%q}}`, id, code, message)
	}
}

func respondWith(t *testing.T, status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("failed to write response: %v", err)
		}
	}
}

// closeConnection drops the connection the way an upstream dying mid-request does.
func closeConnection(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("response writer does not support hijacking")
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("failed to hijack connection: %v", err)
			return
		}
		conn.Close()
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

// stallingAddr returns the address of a server that accepts requests but never answers them.
func stallingAddr(t *testing.T) string {
	t.Helper()
	shutdown := make(chan struct{})
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-shutdown:
		}
	})
	// Releases the handler before the server is closed, so teardown cannot hang on it.
	t.Cleanup(func() { close(shutdown) })
	return server.Listener.Addr().String()
}
