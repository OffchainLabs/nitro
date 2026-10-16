// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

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

func TestTxForwarder_PublishTransaction_ReturnsErrorWhenContextEnds(t *testing.T) {
	assertReturnsErrorWhenContextEnds(t, publishTransaction())
}

func TestTxForwarder_PublishTransactionSync_FailsOverToNextTarget(t *testing.T) {
	assertFailsOverToNextTarget(t, publishTransactionSync())
}

func TestTxForwarder_PublishTransactionSync_ReturnsTargetRejectionWithoutFailover(t *testing.T) {
	assertReturnsTargetRejectionWithoutFailover(t, publishTransactionSync())
}

func TestTxForwarder_PublishTransactionSync_DoesNotLeakTargetWhenAllTargetsFail(t *testing.T) {
	assertDoesNotLeakTargetWhenAllTargetsFail(t, publishTransactionSync())
}

func TestTxForwarder_PublishTransactionSync_ReturnsErrorWhenContextEnds(t *testing.T) {
	assertReturnsErrorWhenContextEnds(t, publishTransactionSync())
}

func TestTxForwarder_PublishTransactionSync_RelaysTargetReceipt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := newSequencerStub(t, sequencerReturnsReceipt)
	forwarder := newTestForwarder(t, ctx, target.URL())

	receipt, served, err := forwarder.PublishTransactionSync(ctx, testTransaction(), time.Second)
	if err != nil || !served {
		t.Fatalf("got served %v, err %v; want the target's receipt", served, err)
	}
	got, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testReceiptJSON {
		t.Fatalf("relayed %s, want %s", got, testReceiptJSON)
	}
}

func TestTxForwarder_PublishTransactionSync_RelaysTargetErrorCodeAndData(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const txHash = "0x0000000000000000000000000000000000000000000000000000000000000001"
	target := newSequencerStub(t, func(id json.RawMessage) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":4,"message":"timed out","data":%q}}`, id, txHash)
	})
	forwarder := newTestForwarder(t, ctx, target.URL())

	_, _, err := forwarder.PublishTransactionSync(ctx, testTransaction(), time.Second)
	var rpcErr rpc.Error
	var dataErr rpc.DataError
	if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != 4 || !errors.As(err, &dataErr) || dataErr.ErrorData() != txHash {
		t.Fatalf("expected the target's code 4 error with data %s, got %v", txHash, err)
	}
}

func TestArbInterface_PublishTransactionSync_ServesOnlyWhenForwardingSyncCalls(t *testing.T) {
	for _, forwardSyncCalls := range []bool{false, true} {
		t.Run(fmt.Sprint("forward-sync-calls=", forwardSyncCalls), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			target := newSequencerStub(t, sequencerReturnsReceipt)
			forwarder := newTestForwarder(t, ctx, target.URL())
			arbInterface, err := NewArbInterface(nil, forwarder, forwardSyncCalls)
			if err != nil {
				t.Fatal(err)
			}

			receipt, served, err := arbInterface.PublishTransactionSync(ctx, testTransaction(), time.Second)
			if err != nil || served != forwardSyncCalls || (receipt != nil) != forwardSyncCalls {
				t.Fatalf("got receipt %v, served %v, err %v; want served %v", receipt, served, err, forwardSyncCalls)
			}
			wantCalls := 0
			if forwardSyncCalls {
				wantCalls = 1
			}
			if got := len(target.calls()); got != wantCalls {
				t.Fatalf("target received %d calls, want %d", got, wantCalls)
			}
		})
	}
}

func TestArbInterface_PublishTransactionSync_SkipsPrecheckWhenNotForwardingSyncCalls(t *testing.T) {
	// No blockchain: a precheck would panic, so this shows none runs.
	arbInterface, err := NewArbInterface(nil, NewTxPreChecker(NewTxDropper(), nil, nil, nil), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, served, err := arbInterface.PublishTransactionSync(context.Background(), testTransaction(), time.Second); served || err != nil {
		t.Fatalf("got served %v, err %v; want the call left to the default handler", served, err)
	}
}

func TestTxDropper_PublishTransactionSync_ServesItsError(t *testing.T) {
	if _, served, err := NewTxDropper().PublishTransactionSync(context.Background(), testTransaction(), time.Second); !served || !errors.Is(err, txDropperErr) {
		t.Fatalf("got served %v, err %v; want txDropperErr served", served, err)
	}
}

func TestSequencer_PublishTransactionSync_RelaysActiveSequencerReceiptWhileInactive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := newSequencerStub(t, sequencerReturnsReceipt)
	sequencer := &Sequencer{forwarder: newTestForwarder(t, ctx, target.URL())}

	receipt, served, err := sequencer.PublishTransactionSync(ctx, testTransaction(), time.Second)
	if err != nil || !served {
		t.Fatalf("got served %v, err %v; want the active sequencer's receipt", served, err)
	}
	if got, err := json.Marshal(receipt); err != nil || string(got) != testReceiptJSON {
		t.Fatalf("relayed %s (%v), want %s", got, err, testReceiptJSON)
	}
}

func TestSequencer_PublishTransactionSync_LeavesCallToGethWhenForwarderStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := newSequencerStub(t, sequencerReturnsReceipt)
	forwarder := newTestForwarder(t, ctx, target.URL())
	forwarder.Disable() // as when this sequencer has just become active
	sequencer := &Sequencer{forwarder: forwarder}

	if _, served, err := sequencer.PublishTransactionSync(ctx, testTransaction(), time.Second); served || err != nil {
		t.Fatalf("got served %v, err %v; want the call left to the default handler", served, err)
	}
	if got := target.calls(); len(got) != 0 {
		t.Fatalf("disabled forwarder reached the target: %v", got)
	}
}

func TestSequencer_PublishTransactionSync_LeavesActiveSequencerToTheLocalWait(t *testing.T) {
	if _, served, err := (&Sequencer{}).PublishTransactionSync(context.Background(), testTransaction(), time.Second); served || err != nil {
		t.Fatalf("got served %v, err %v; want the call left to the default handler", served, err)
	}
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

func TestTxForwarder_PublishExpressLaneTransaction_ReturnsErrorWhenContextEnds(t *testing.T) {
	assertReturnsErrorWhenContextEnds(t, publishExpressLaneTransaction())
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

func TestTxForwarder_PublishAuctionResolutionTransaction_ReturnsErrorWhenContextEnds(t *testing.T) {
	assertReturnsErrorWhenContextEnds(t, publishAuctionResolutionTransaction())
}

func TestTerminalError(t *testing.T) {
	const targetURL = "http://sequencer.example:8547/v3/deadbeefsecretkey"
	rejection := stubRPCError{code: -32000, message: "nonce too low"}
	transportFailure := func(cause error) error {
		return fmt.Errorf("Post %q: %w", targetURL, cause)
	}

	for _, tc := range []struct {
		name       string
		newContext func(t *testing.T) context.Context
		err        error
		wantErr    error
	}{
		{
			name:       "target rejection",
			newContext: liveContext,
			err:        rejection,
			wantErr:    rejection,
		},
		{
			// The rejection answers the transaction itself, so it outranks the ended context.
			name:       "target rejection once the context is cancelled",
			newContext: cancelledContext,
			err:        rejection,
			wantErr:    rejection,
		},
		{
			name:       "transport failure once the context is cancelled",
			newContext: cancelledContext,
			err:        transportFailure(context.Canceled),
			wantErr:    context.Canceled,
		},
		{
			name:       "transport failure once the deadline has passed",
			newContext: expiredContext,
			err:        transportFailure(context.DeadlineExceeded),
			wantErr:    context.DeadlineExceeded,
		},
		{
			name:       "transport failure with time left to try another target",
			newContext: liveContext,
			err:        transportFailure(errors.New("connection refused")),
			wantErr:    nil,
		},
		{
			name:       "target rejection wrapped by a caller",
			newContext: liveContext,
			err:        fmt.Errorf("forwarding to target %v: %w", targetURL, rejection),
			wantErr:    rejection,
		},
		{
			name:       "target is not sequencing",
			newContext: liveContext,
			err:        stubRPCError{code: noSequencerErrorCode, message: ErrNoSequencer.Error()},
			wantErr:    nil,
		},
		{
			name:       "target is not sequencing once the context is cancelled",
			newContext: cancelledContext,
			err:        stubRPCError{code: noSequencerErrorCode, message: ErrNoSequencer.Error()},
			wantErr:    context.Canceled,
		},
		{
			name:       "target rejection sharing the not-sequencing code",
			newContext: liveContext,
			err:        stubRPCError{code: noSequencerErrorCode, message: "transaction rejected"},
			wantErr:    stubRPCError{code: noSequencerErrorCode, message: "transaction rejected"},
		},
		{
			name:       "http status from a gateway in front of the target",
			newContext: liveContext,
			err:        rpc.HTTPError{StatusCode: 503, Status: "503 Service Unavailable"},
			wantErr:    nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := terminalError(tc.newContext(t), tc.err)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error %v, got %v", tc.wantErr, err)
			}
			if err != nil && strings.Contains(err.Error(), targetURL) {
				t.Fatalf("forwarding target reached the submitter: %v", err)
			}
		})
	}
}

// stubRPCError is a target's own answer to the request, as the rpc client reports it.
type stubRPCError struct {
	code    int
	message string
}

func (e stubRPCError) Error() string  { return e.message }
func (e stubRPCError) ErrorCode() int { return e.code }

var _ rpc.Error = stubRPCError{}

func liveContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return ctx
}

func cancelledContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func expiredContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	t.Cleanup(cancel)
	return ctx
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
		{
			name:          "gateway reports the upstream is unavailable",
			brokenHandler: respondWith(t, http.StatusServiceUnavailable, "upstream unavailable"),
		},
		{
			name:          "target is not sequencing",
			brokenHandler: notSequencing(t),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			brokenTarget := "http://" + deadTCPAddr(t)
			if tc.brokenHandler != nil {
				brokenTarget = newTestServer(t, tc.brokenHandler).URL
			}
			healthy := newSequencerStub(t, op.accepts)

			forwarder := newTestForwarder(t, ctx, brokenTarget, healthy.URL())
			if len(forwarder.targets) != 2 || forwarder.targets[0] == healthy.URL() {
				t.Fatalf("expected a distinct broken target ahead of the healthy one, got %v", forwarder.targets)
			}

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
			healthy := newSequencerStub(t, op.accepts)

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
		unusableTarget func(t *testing.T) string
	}{
		{
			name:           "connection refused",
			unusableTarget: deadTCPAddr,
		},
		{
			name:           "response is not json",
			unusableTarget: notJSONAddr,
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

// Once the forwarder's context is done, the submission is over: the reason is reported to the
// submitter instead of being retried against targets that cannot answer either.
func assertReturnsErrorWhenContextEnds(t *testing.T, op publishOp) {
	t.Helper()
	for _, tc := range []struct {
		name                string
		timeout             time.Duration
		firstTarget         func(t *testing.T, cancel context.CancelFunc) string
		cancelBeforePublish bool
		wantErr             error
	}{
		{
			name:    "cancelled before the submission",
			timeout: 5 * time.Second,
			firstTarget: func(t *testing.T, _ context.CancelFunc) string {
				return newSequencerStub(t, op.accepts).URL()
			},
			cancelBeforePublish: true,
			wantErr:             context.Canceled,
		},
		{
			name:        "cancelled while the first target holds the request",
			timeout:     5 * time.Second,
			firstTarget: cancellingAddr,
			wantErr:     context.Canceled,
		},
		{
			name:    "timeout elapses while the first target holds the request",
			timeout: 200 * time.Millisecond,
			firstTarget: func(t *testing.T, _ context.CancelFunc) string {
				return "http://" + stallingAddr(t)
			},
			wantErr: context.DeadlineExceeded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			first := tc.firstTarget(t, cancel)
			healthy := newSequencerStub(t, op.accepts)

			forwarder := newTestForwarder(t, ctx, first, healthy.URL())
			forwarder.timeout = tc.timeout
			if tc.cancelBeforePublish {
				cancel()
			}

			err := op.publish(ctx, forwarder)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected %v, got %v", tc.wantErr, err)
			}
			if strings.Contains(err.Error(), first) {
				t.Fatalf("forwarding target reached the submitter: %v", err)
			}
			if got := healthy.calls(); len(got) != 0 {
				t.Fatalf("submission was offered to a further target: %v", got)
			}
		})
	}
}

// publishOp is one of the forwarder's publish methods, paired with the JSON-RPC call it makes
// and the rejections a target answers it with.
type publishOp struct {
	rpcMethod  string
	accepts    sequencerResponse
	rejections []string
	publish    func(ctx context.Context, forwarder *TxForwarder) error
}

func publishTransaction() publishOp {
	return publishOp{
		rpcMethod:  "eth_sendRawTransaction",
		accepts:    sequencerAccepts,
		rejections: []string{"nonce too low", "replacement transaction underpriced", "intrinsic gas too low"},
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			return forwarder.PublishTransaction(ctx, testTransaction(), nil)
		},
	}
}

func publishTransactionSync() publishOp {
	return publishOp{
		rpcMethod:  "eth_sendRawTransactionSync",
		accepts:    sequencerReturnsReceipt,
		rejections: []string{"nonce too low", "replacement transaction underpriced", "intrinsic gas too low"},
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			_, _, err := forwarder.PublishTransactionSync(ctx, testTransaction(), 100*time.Millisecond)
			return err
		},
	}
}

func publishExpressLaneTransaction() publishOp {
	return publishOp{
		rpcMethod:  "timeboost_sendExpressLaneTransaction",
		accepts:    sequencerAccepts,
		rejections: []string{"NOT_EXPRESS_LANE_CONTROLLER", "SEQUENCE_NUMBER_TOO_LOW", "WRONG_CHAIN_ID"},
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			return forwarder.PublishExpressLaneTransaction(ctx, testExpressLaneSubmission())
		},
	}
}

func publishAuctionResolutionTransaction() publishOp {
	return publishOp{
		rpcMethod:  "auctioneer_submitAuctionResolutionTransaction",
		accepts:    sequencerAccepts,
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

const testReceiptJSON = `{"blockHash":"0x01","logs":[],"status":"0x1"}`

func sequencerReturnsReceipt(id json.RawMessage) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, id, testReceiptJSON)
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

// notSequencing serves every publish method with the ErrNoSequencer of a sequencer that has stopped.
func notSequencing(t *testing.T) http.HandlerFunc {
	t.Helper()
	server := rpc.NewServer()
	t.Cleanup(server.Stop)
	for _, namespace := range []string{"eth", "timeboost", "auctioneer"} {
		if err := server.RegisterName(namespace, stoppedSequencerAPI{}); err != nil {
			t.Fatal(err)
		}
	}
	return server.ServeHTTP
}

type stoppedSequencerAPI struct{}

func (stoppedSequencerAPI) SendRawTransaction(hexutil.Bytes) (common.Hash, error) {
	return common.Hash{}, ErrNoSequencer
}

func (stoppedSequencerAPI) SendRawTransactionSync(hexutil.Bytes, *uint64) (map[string]interface{}, error) {
	return nil, ErrNoSequencer
}

func (stoppedSequencerAPI) SendExpressLaneTransaction(json.RawMessage) error {
	return ErrNoSequencer
}

func (stoppedSequencerAPI) SubmitAuctionResolutionTransaction(json.RawMessage) error {
	return ErrNoSequencer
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

// cancellingAddr returns the URL of a server that, instead of answering, cancels the context the
// forwarder was initialized with, the way a shutdown does mid-request.
func cancellingAddr(t *testing.T, cancel context.CancelFunc) string {
	t.Helper()
	shutdown := make(chan struct{})
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		cancel()
		select {
		case <-r.Context().Done():
		case <-shutdown:
		}
	})
	t.Cleanup(func() { close(shutdown) })
	return server.URL
}

// notJSONAddr returns the address of a server that answers with something other than JSON-RPC,
// the way a proxy in front of a dead upstream does.
func notJSONAddr(t *testing.T) string {
	t.Helper()
	server := newTestServer(t, respondWith(t, http.StatusOK, "<html>502 Bad Gateway</html>"))
	return server.Listener.Addr().String()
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
