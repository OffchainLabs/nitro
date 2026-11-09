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
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/arbitrum_types"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/offchainlabs/nitro/timeboost"
)

func TestTxForwarder_FailsOverToNextTarget(t *testing.T) {
	for _, op := range []publishOp{publishTransaction(), publishTransactionSync(), publishExpressLaneTransaction(), publishAuctionResolutionTransaction()} {
		for _, tc := range []struct {
			name          string
			brokenHandler http.Handler
		}{
			{
				name:          "connection refused",
				brokenHandler: refuse,
			},
			{
				name:          "connection closed without a response",
				brokenHandler: closeConnection(t),
			},
			{
				name:          "response is not json",
				brokenHandler: respondWith(t, http.StatusOK, static("<html>502 Bad Gateway</html>")),
			},
			{
				name:          "response is not a json-rpc message",
				brokenHandler: respondWith(t, http.StatusOK, static(`["not", "a", "response"]`)),
			},
			{
				name:          "response is truncated",
				brokenHandler: respondWith(t, http.StatusOK, static(`{"jsonrpc":"2.0","id":1,"res`)),
			},
			{
				name:          "gateway reports the upstream is unavailable",
				brokenHandler: respondWith(t, http.StatusServiceUnavailable, static("upstream unavailable")),
			},
			{
				name: "target is not sequencing",
				brokenHandler: respondWith(t, http.StatusOK, func(r *http.Request) string {
					return sequencerRejects(decodeRequest(t, r).ID, ErrNoSequencer)
				}),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					network := newPipeNetwork(t)

					brokenTarget := network.startTarget(tc.brokenHandler)
					healthyTargetRecord := newCallRecord(t)
					healthyTarget := network.startTarget(healthyTargetRecord.answering(op.respond))
					forwarder := newTestForwarder(t, ctx).WithTargets(brokenTarget, healthyTarget).WithTransport(network.transport).Build()

					require.NoError(t, op.publish(ctx, forwarder), "expected the submission to reach the healthy target")
					assert.Equal(t, []string{op.rpcMethod}, healthyTargetRecord.calls(),
						"healthy target should receive exactly one %s call", op.rpcMethod,
					)
				})
			})
		}
	}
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

func TestTxForwarder_PublishTransactionSync_ReturnsTargetRejectionWithoutFailover(t *testing.T) {
	assertReturnsTargetRejectionWithoutFailover(t, publishTransactionSync())
}

func TestTxForwarder_PublishTransactionSync_DoesNotLeakTargetWhenAllTargetsFail(t *testing.T) {
	assertDoesNotLeakTargetWhenAllTargetsFail(t, publishTransactionSync())
}

func TestTxForwarder_PublishTransactionSync_ReturnsErrorWhenContextEnds(t *testing.T) {
	assertReturnsErrorWhenContextEnds(t, publishTransactionSync())
}

func TestTxForwarder_PublishTransactionSync_RelaysTargetErrorCodeAndData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newPipeNetwork(t)
		const txHash = "0x0000000000000000000000000000000000000000000000000000000000000001"
		target := network.startTarget(respondWith(t, http.StatusOK, func(r *http.Request) string {
			return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":4,"message":"timed out","data":%q}}`, decodeRequest(t, r).ID, txHash)
		}))
		forwarder := newTestForwarder(t, ctx).WithTargets(target).WithTransport(network.transport).Build()

		_, err := forwarder.PublishTransaction(ctx, testTransaction(), arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.ProvisionalReceiptAtExecution})
		var rpcErr rpc.Error
		var dataErr rpc.DataError
		if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != 4 || !errors.As(err, &dataErr) || dataErr.ErrorData() != txHash {
			t.Fatalf("expected the target's code 4 error with data %s, got %v", txHash, err)
		}
	})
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

// A valid error from a target should be returned
func assertReturnsTargetRejectionWithoutFailover(t *testing.T, op publishOp) {
	t.Helper()
	for _, rejection := range op.rejections {
		t.Run(rejection, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				network := newPipeNetwork(t)

				rejecting := rejectingTarget(network, rejection)
				healthy := newCallRecord(t)
				healthyTarget := network.startTarget(healthy.answering(op.respond))

				forwarder := newTestForwarder(t, ctx).WithTargets(rejecting, healthyTarget).WithTransport(network.transport).Build()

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
		})
	}
}

// Once every target has failed, an error is returned without any URL details
func assertDoesNotLeakTargetWhenAllTargetsFail(t *testing.T, op publishOp) {
	t.Helper()
	const secret = "deadbeefsecretkey"
	for _, tc := range []struct {
		name            string
		unusableHandler http.Handler
	}{
		{
			name:            "connection refused",
			unusableHandler: refuse,
		},
		{
			name:            "response is not json",
			unusableHandler: respondWith(t, http.StatusOK, static("<html>502 Bad Gateway</html>")),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				network := newPipeNetwork(t)

				urls := []string{network.startTarget(tc.unusableHandler), network.startTarget(tc.unusableHandler)}
				var targets []string
				for _, url := range urls {
					targets = append(targets, url+"/v3/"+secret)
				}

				forwarder := newTestForwarder(t, ctx).WithTargets(targets...).WithTransport(network.transport).Build()

				err := op.publish(ctx, forwarder)
				if err == nil {
					t.Fatal("expected an error")
				}
				for _, url := range urls {
					if addr := strings.TrimPrefix(url, "http://"); strings.Contains(err.Error(), addr) {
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
		firstTarget         targetStarter
		cancelBeforePublish bool
		wantErr             error
		timedOut            bool
	}{
		{
			name:                "cancelled before the submission",
			firstTarget:         acceptingTarget,
			cancelBeforePublish: true,
			wantErr:             context.Canceled,
		},
		{
			name:        "cancelled while the first target holds the request",
			firstTarget: cancellingTarget,
			wantErr:     context.Canceled,
		},
		{
			// The only case with a deadline: the target never answers, so the deadline is the only
			// way out and the case cannot race.
			name:        "timeout elapses while the first target holds the request",
			timeout:     200 * time.Millisecond,
			firstTarget: stallingTarget,
			wantErr:     context.DeadlineExceeded,
			timedOut:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				network := newPipeNetwork(t)

				first := tc.firstTarget(network, cancel, op)
				healthy := newCallRecord(t)
				healthyTarget := network.startTarget(healthy.answering(op.respond))

				forwarder := newTestForwarder(t, ctx).WithTargets(first, healthyTarget).WithTimeout(tc.timeout).WithTransport(network.transport).Build()
				if tc.cancelBeforePublish {
					cancel()
				}

				err := op.publish(ctx, forwarder)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected %v, got %v", tc.wantErr, err)
				}
				if tc.timedOut {
					// The target may have sequenced the tx: a sync submitter gets the EIP-7966 answer
					// with the hash, a plain one the bare deadline.
					if op.waitsForReceipt {
						assertSyncTimeout(t, err, testTransaction())
					} else if err != context.DeadlineExceeded { //nolint:errorlint // the bare deadline, not one wrapped in a coded answer
						t.Fatalf("expected the bare context.DeadlineExceeded, got %v", err)
					}
				}
				if strings.Contains(err.Error(), first) {
					t.Fatalf("forwarding target reached the submitter: %v", err)
				}
				if got := healthy.calls(); len(got) != 0 {
					t.Fatalf("submission was offered to a further target: %v", got)
				}
			})
		})
	}
}

// publishOp is one of the forwarder's publish methods, paired with the JSON-RPC call it makes
// and the rejections a target answers it with.
type publishOp struct {
	rpcMethod       string
	respond         func(id json.RawMessage) string
	rejections      []string
	waitsForReceipt bool
	publish         func(ctx context.Context, forwarder *TxForwarder) error
}

func publishTransaction() publishOp {
	return publishOp{
		rpcMethod:  "eth_sendRawTransaction",
		respond:    sequencerAccepts,
		rejections: []string{"nonce too low", "replacement transaction underpriced", "intrinsic gas too low"},
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			_, err := forwarder.PublishTransaction(ctx, testTransaction(), arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtBlockPersisted})
			return err
		},
	}
}

func publishTransactionSync() publishOp {
	return publishOp{
		rpcMethod:       "eth_sendRawTransactionSync",
		respond:         sequencerReturnsReceipt,
		rejections:      []string{"nonce too low", "replacement transaction underpriced", "intrinsic gas too low"},
		waitsForReceipt: true,
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			// No client timeout: the forwarder adds it to its own window, and a deadline would give the
			// cases that expect an answer a second way to end.
			_, err := forwarder.PublishTransaction(ctx, testTransaction(), arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.ProvisionalReceiptAtExecution})
			return err
		},
	}
}

func publishExpressLaneTransaction() publishOp {
	return publishOp{
		rpcMethod:  "timeboost_sendExpressLaneTransaction",
		respond:    sequencerAccepts,
		rejections: []string{"NOT_EXPRESS_LANE_CONTROLLER", "SEQUENCE_NUMBER_TOO_LOW", "WRONG_CHAIN_ID"},
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			return forwarder.PublishExpressLaneTransaction(ctx, testExpressLaneSubmission())
		},
	}
}

func publishAuctionResolutionTransaction() publishOp {
	return publishOp{
		rpcMethod:  "auctioneer_submitAuctionResolutionTransaction",
		respond:    sequencerAccepts,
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

// The forwarder tests run inside a synctest bubble on an in-memory network. Every target is a real
// http.Server on a name of that network, and every connection is a net.Pipe, so a wait on the wire
// is a channel wait the bubble can see: the clock only moves once every goroutine is blocked, and
// a deadline can neither drift nor race an answer. The helpers below start one kind of target each
// and return its URL.

// pipeNetwork is the in-memory network: names mapped to listeners, and the transport that dials
// them.
type pipeNetwork struct {
	t         *testing.T
	transport *http.Transport

	mutex     sync.Mutex
	hosts     int
	listeners map[string]*pipeListener
}

func newPipeNetwork(t *testing.T) *pipeNetwork {
	t.Helper()
	network := &pipeNetwork{t: t, listeners: map[string]*pipeListener{}}
	network.transport = &http.Transport{DialContext: network.dial}
	t.Cleanup(network.transport.CloseIdleConnections)
	return network
}

// refuse is the handler of a target nothing listens on: there is none, so dialing the name is
// refused.
var refuse http.Handler

// startTarget starts an http.Server serving handler on a fresh name and returns its URL. With the
// refuse handler it starts nothing and only hands out the name.
func (n *pipeNetwork) startTarget(handler http.Handler) string {
	n.t.Helper()
	addr := n.newAddr()
	if handler == nil {
		return "http://" + addr
	}
	listener := &pipeListener{addr: addr, conns: make(chan net.Conn), closed: make(chan struct{})}
	n.mutex.Lock()
	n.listeners[addr] = listener
	n.mutex.Unlock()

	server := &http.Server{Handler: handler}
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			n.t.Errorf("target %s stopped serving: %v", addr, err)
		}
	}()
	// Close ends the listener and every connection, so the handlers and the client's connection
	// goroutines all exit before the bubble does.
	n.t.Cleanup(func() { server.Close() })
	return "http://" + addr
}

// newAddr returns a host:port no target has used yet.
func (n *pipeNetwork) newAddr() string {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	n.hosts++
	return fmt.Sprintf("target-%d.test:8547", n.hosts)
}

// dial connects the transport to the listener registered for addr through a fresh net.Pipe, or
// refuses the connection when nothing listens there.
func (n *pipeNetwork) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	n.mutex.Lock()
	listener := n.listeners[addr]
	n.mutex.Unlock()
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	if listener == nil {
		return nil, refused
	}
	client, server := net.Pipe()
	select {
	case listener.conns <- server:
		return client, nil
	case <-listener.closed:
		client.Close()
		return nil, refused
	case <-ctx.Done():
		client.Close()
		return nil, ctx.Err()
	}
}

// pipeListener hands an http.Server the server ends of the pipes the network dials.
type pipeListener struct {
	addr   string
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.addr) }

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

// targetStarter starts the first target of a case. It gets the forwarder's cancel and the op under
// test, and each kind of target uses what it needs.
type targetStarter func(network *pipeNetwork, cancel context.CancelFunc, op publishOp) string

// acceptingTarget starts a target that accepts every request with op's canned answer.
func acceptingTarget(network *pipeNetwork, _ context.CancelFunc, op publishOp) string {
	network.t.Helper()
	return network.startTarget(respondWith(network.t, http.StatusOK, func(r *http.Request) string {
		return op.respond(decodeRequest(network.t, r).ID)
	}))
}

// rejectingTarget starts a target that answers every request with a rejection carrying message,
// the way a sequencer refuses a bad tx.
func rejectingTarget(network *pipeNetwork, message string) string {
	network.t.Helper()
	return network.startTarget(respondWith(network.t, http.StatusOK, func(r *http.Request) string {
		return sequencerRejects(decodeRequest(network.t, r).ID, errors.New(message))
	}))
}

// stallingTarget starts a target that accepts requests but never answers them.
func stallingTarget(network *pipeNetwork, _ context.CancelFunc, _ publishOp) string {
	network.t.Helper()
	return holdingTarget(network, func() {})
}

// cancellingTarget starts a target that, instead of answering, cancels the context the forwarder
// was initialized with, the way a shutdown does mid-request.
func cancellingTarget(network *pipeNetwork, cancel context.CancelFunc, _ publishOp) string {
	network.t.Helper()
	return holdingTarget(network, cancel)
}

// holdingTarget starts a target that runs onRequest and then holds the request open until the
// client gives up.
func holdingTarget(network *pipeNetwork, onRequest func()) string {
	network.t.Helper()
	shutdown := make(chan struct{})
	target := network.startTarget(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		onRequest()
		select {
		case <-r.Context().Done():
		case <-shutdown:
		}
	}))
	// Registered after the server's close, so it runs first and releases the handler before the
	// server is closed; teardown cannot hang on it.
	network.t.Cleanup(func() { close(shutdown) })
	return target
}

// forwarderBuilder assembles a TxForwarder for a test. The With methods set what a case needs and
// Build initializes the forwarder against ctx and registers its shutdown.
type forwarderBuilder struct {
	t         *testing.T
	ctx       context.Context
	targets   []string
	timeout   time.Duration
	transport *http.Transport
}

func newTestForwarder(t *testing.T, ctx context.Context) *forwarderBuilder {
	t.Helper()
	return &forwarderBuilder{t: t, ctx: ctx}
}

// WithTargets sets the forwarding targets, tried in order.
func (b *forwarderBuilder) WithTargets(targets ...string) *forwarderBuilder {
	b.targets = targets
	return b
}

// WithTimeout bounds every forwarded call. The default is no deadline: a target that is meant to
// answer does so at once, and a deadline would only add a second way for a case to end.
func (b *forwarderBuilder) WithTimeout(timeout time.Duration) *forwarderBuilder {
	b.timeout = timeout
	return b
}

// WithTransport replaces the forwarder's HTTP transport.
func (b *forwarderBuilder) WithTransport(transport *http.Transport) *forwarderBuilder {
	b.transport = transport
	return b
}

func (b *forwarderBuilder) Build() *TxForwarder {
	b.t.Helper()
	forwarder := NewForwarder(b.targets, &DefaultSequencerForwarderConfig)
	forwarder.timeout = b.timeout
	if b.transport != nil {
		forwarder.transport = b.transport
	}
	if err := forwarder.Initialize(b.ctx); err != nil {
		b.t.Fatalf("initialize: %v", err)
	}
	b.t.Cleanup(forwarder.StopAndWait)
	return forwarder
}

// callRecord remembers the JSON-RPC methods a target was asked, so a test can check whether the
// target was reached. The target is started with the handler answering returns.
type callRecord struct {
	t *testing.T

	mutex   sync.Mutex
	methods []string
}

func newCallRecord(t *testing.T) *callRecord {
	t.Helper()
	return &callRecord{t: t}
}

// answering returns a handler that records each request's method and answers with the reply
// answer builds for the request's id.
func (r *callRecord) answering(answer func(id json.RawMessage) string) http.Handler {
	return respondWith(r.t, http.StatusOK, func(req *http.Request) string {
		request := decodeRequest(r.t, req)
		r.mutex.Lock()
		r.methods = append(r.methods, request.Method)
		r.mutex.Unlock()
		return answer(request.ID)
	})
}

// calls returns the JSON-RPC methods the target has answered, in order.
func (r *callRecord) calls() []string {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return append([]string(nil), r.methods...)
}

// respondWith returns a handler that answers every request with status and the body respond
// builds from the request.
func respondWith(t *testing.T, status int, respond func(r *http.Request) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := respond(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("failed to write response: %v", err)
		}
	}
}

// static returns a respond func that sends body whatever the request says.
func static(body string) func(*http.Request) string {
	return func(*http.Request) string { return body }
}

// jsonRPCRequest is the part of a request a reply needs: the id to echo and the method asked.
type jsonRPCRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
}

// decodeRequest reads the JSON-RPC request r carries. The body can be read once, so a respond
// func calls it once and keeps the result.
func decodeRequest(t *testing.T, r *http.Request) jsonRPCRequest {
	var request jsonRPCRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		t.Errorf("target received an undecodable request: %v", err)
	}
	return request
}

// The replies a sequencer gives, each echoing the request id so the rpc client can match it.

func sequencerAccepts(id json.RawMessage) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":"0x%064x"}`, id, 1)
}

func sequencerReturnsReceipt(id json.RawMessage) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"status":"0x1"}}`, id)
}

// sequencerRejects carries err's message and, as the rpc server does, its code when it has one
// and the generic -32000 otherwise.
func sequencerRejects(id json.RawMessage, err error) string {
	code := -32000
	var coded rpc.Error
	if errors.As(err, &coded) {
		code = coded.ErrorCode()
	}
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":%q}}`, id, code, err.Error())
}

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
