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

func sequencerAccepts(id json.RawMessage) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":"0x%064x"}`, id, 1)
}

func sequencerReturnsReceipt(id json.RawMessage) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"status":"0x1"}}`, id)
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

var allOps = []struct {
	rpcMethod       string
	successResponse func(id json.RawMessage) string
	publish         func(ctx context.Context, forwarder *TxForwarder) error
}{
	{
		rpcMethod:       "eth_sendRawTransaction",
		successResponse: sequencerAccepts,
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			_, err := forwarder.PublishTransaction(ctx, testTransaction(),
				arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.NoReceiptAtBlockPersisted})
			return err
		},
	}, {
		rpcMethod:       "eth_sendRawTransactionSync",
		successResponse: sequencerReturnsReceipt,
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			_, err := forwarder.PublishTransaction(ctx, testTransaction(),
				arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.ProvisionalReceiptAtExecution})
			return err
		},
	}, {
		rpcMethod:       "timeboost_sendExpressLaneTransaction",
		successResponse: sequencerAccepts,
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			return forwarder.PublishExpressLaneTransaction(ctx, testExpressLaneSubmission())
		},
	}, {
		rpcMethod:       "auctioneer_submitAuctionResolutionTransaction",
		successResponse: sequencerAccepts,
		publish: func(ctx context.Context, forwarder *TxForwarder) error {
			return forwarder.PublishAuctionResolutionTransaction(ctx, testTransaction())
		},
	},
}

func TestTxForwarder_FailsOverToNextTarget(t *testing.T) {
	for _, op := range allOps {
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
			t.Run(fmt.Sprintf("%s/%s", op.rpcMethod, tc.name), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					network := newPipeNetwork(t)

					brokenTarget := network.startTarget(tc.brokenHandler)
					healthyTargetRecord := newCallRecord(t)
					healthyTarget := network.startTarget(healthyTargetRecord.answering(op.successResponse))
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

func TestTxForwarder_ReturnsTargetRejectionWithoutFailover(t *testing.T) {
	for _, op := range allOps {
		t.Run(op.rpcMethod, func(t *testing.T) {
			const rejection = "target rejection message"
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				network := newPipeNetwork(t)

				rejecting := rejectingTarget(network, rejection)
				healthyTargetRecord := newCallRecord(t)
				healthyTarget := network.startTarget(healthyTargetRecord.answering(op.successResponse))

				forwarder := newTestForwarder(t, ctx).WithTargets(rejecting, healthyTarget).WithTransport(network.transport).Build()

				require.EqualError(t, op.publish(ctx, forwarder), rejection)
				assert.Empty(t, healthyTargetRecord.calls(),
					"rejected submission was offered to a further target",
				)
			})
		})
	}
}

func TestTxForwarder_DoesNotLeakTargetWhenAllTargetsFail(t *testing.T) {
	for _, op := range allOps {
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
			t.Run(fmt.Sprintf("%s/%s", op.rpcMethod, tc.name), func(t *testing.T) {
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
					// The exact match already rules out a leak; the explicit check states the
					// property and keeps guarding it if the match is ever loosened.
					require.EqualError(t, err, "failed to publish transaction to any of the forwarding targets")
					forbidden := []string{secret}
					for _, url := range urls {
						forbidden = append(forbidden, strings.TrimPrefix(url, "http://"))
					}
					assertNoLeak(t, err, forbidden...)
				})
			})
		}
	}
}

// A shutdown while a target holds the request ends the submission with the cancel reason: the
// in-flight request is aborted and no further target is tried, since none could be awaited.
func TestTxForwarder_StopsWhenShutDownMidRequest(t *testing.T) {
	for _, op := range allOps {
		t.Run(op.rpcMethod, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, shutdown := context.WithCancel(context.Background())
				defer shutdown()
				network := newPipeNetwork(t)

				heldTargetRecord := newCallRecord(t)
				heldTarget := network.startTarget(heldTargetRecord.heldUntilAborted())
				healthyTargetRecord := newCallRecord(t)
				healthyTarget := network.startTarget(healthyTargetRecord.answering(op.successResponse))
				forwarder := newTestForwarder(t, ctx).WithTargets(heldTarget, healthyTarget).WithTransport(network.transport).Build()

				result := make(chan error, 1)
				go func() { result <- op.publish(ctx, forwarder) }()
				synctest.Wait() // everything is blocked: the first target holds the request
				shutdown()

				err := <-result
				require.Equal(t, context.Canceled, err, "the submission did not end with the bare cancel reason")
				assertNoLeak(t, err, heldTarget)
				synctest.Wait() // the abort has reached the held handler
				assert.Equal(t, 1, heldTargetRecord.aborts(), "the shutdown did not reach the in-flight request")
				assert.Empty(t, healthyTargetRecord.calls(), "the submission was offered to a further target")
			})
		})
	}
}

// The forwarder's own deadline ends the submission the same way, with the bare deadline. A sync
// submitter gets no EIP-7966 code 4 for it: nothing shows the target took the tx. The clock runs
// on the bubble, so a 5 s window costs nothing.
func TestTxForwarder_StopsAtDeadline(t *testing.T) {
	for _, op := range allOps {
		t.Run(op.rpcMethod, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				network := newPipeNetwork(t)

				heldTargetRecord := newCallRecord(t)
				heldTarget := network.startTarget(heldTargetRecord.heldUntilAborted())
				healthyTargetRecord := newCallRecord(t)
				healthyTarget := network.startTarget(healthyTargetRecord.answering(op.successResponse))
				forwarder := newTestForwarder(t, ctx).WithTargets(heldTarget, healthyTarget).WithTimeout(5 * time.Second).WithTransport(network.transport).Build()

				err := op.publish(ctx, forwarder)
				require.Equal(t, context.DeadlineExceeded, err, "the submission did not end with the bare deadline")
				assertNoLeak(t, err, heldTarget)
				synctest.Wait() // the abort has reached the held handler
				assert.Equal(t, 1, heldTargetRecord.aborts(), "the deadline did not abort the in-flight request")
				assert.Empty(t, healthyTargetRecord.calls(), "the submission was offered to a further target")
			})
		})
	}
}

// A target that answers late but inside the window is waited for, not abandoned.
func TestTxForwarder_WaitsForSlowTarget(t *testing.T) {
	for _, op := range allOps {
		t.Run(op.rpcMethod, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				network := newPipeNetwork(t)

				slowTargetRecord := newCallRecord(t)
				slowTarget := network.startTarget(slowTargetRecord.answeringAfter(5*time.Second-1*time.Millisecond, op.successResponse))
				forwarder := newTestForwarder(t, ctx).WithTargets(slowTarget).WithTimeout(5 * time.Second).WithTransport(network.transport).Build()

				require.NoError(t, op.publish(ctx, forwarder), "the slow answer was not waited for")
				assert.Equal(t, []string{op.rpcMethod}, slowTargetRecord.calls(), "the target did not receive the submission")
			})
		})
	}
}

// With no timeout of its own the forwarder sets no deadline, so the submitter's wait window does
// not become one. The target runs that window on its own clock, which starts later, so its answer
// arrives after the window has passed on the forwarder's side and must still be relayed.
func TestTxForwarder_PublishTransactionSync_SetsNoDeadlineWithoutOwnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newPipeNetwork(t)

		const submitterTimeout = 5 * time.Second
		lateTargetRecord := newCallRecord(t)
		lateTarget := network.startTarget(lateTargetRecord.answeringAfter(submitterTimeout+1*time.Millisecond, sequencerReturnsReceipt))
		forwarder := newTestForwarder(t, ctx).WithTargets(lateTarget).WithTimeout(0).WithTransport(network.transport).Build()

		receipt, err := forwarder.PublishTransaction(ctx, testTransaction(),
			arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.ProvisionalReceiptAtExecution, Timeout: submitterTimeout})
		require.NoError(t, err, "the answer after the submitter's wait window was not waited for")
		assert.Equal(t, json.RawMessage(`"0x1"`), receipt["status"], "the target's receipt was not relayed")
		assert.Equal(t, []string{"eth_sendRawTransactionSync"}, lateTargetRecord.calls(), "the target did not receive the submission")
	})
}

// The submitter's context is ignored on purpose: once a target has the tx it may sequence it, so a
// submitter hanging up must not abort the forward.
func TestTxForwarder_IgnoresSubmitterHangUp(t *testing.T) {
	for _, op := range allOps {
		t.Run(op.rpcMethod, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				network := newPipeNetwork(t)

				targetRecord := newCallRecord(t)
				target := network.startTarget(targetRecord.answering(op.successResponse))
				forwarder := newTestForwarder(t, ctx).WithTargets(target).WithTransport(network.transport).Build()

				submitterCtx, hangUp := context.WithCancel(context.Background())
				hangUp()

				require.NoError(t, op.publish(submitterCtx, forwarder), "the forward should have ignored the submitter's context and forward anyway")
				assert.Equal(t, []string{op.rpcMethod}, targetRecord.calls(), "the target did not receive the submission")
			})
		})
	}
}

// The target's own EIP-7966 code 4 answer reaches the submitter with its code and tx hash intact.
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

		_, err := forwarder.PublishTransaction(ctx, testTransaction(),
			arbitrum_types.PublishTxnRequestParams{WaitMode: arbitrum_types.ProvisionalReceiptAtExecution})
		var rpcErr rpc.Error
		var dataErr rpc.DataError
		if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != 4 || !errors.As(err, &dataErr) || dataErr.ErrorData() != txHash {
			t.Fatalf("expected the target's code 4 error with data %s, got %v", txHash, err)
		}
	})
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
			assertNoLeak(t, err, targetURL)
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

// assertNoLeak fails when any of forbidden appears in err's text, the way the RPC server would
// send it: a submitter must never learn a target's address or the credentials in its URL.
func assertNoLeak(t *testing.T, err error, forbidden ...string) {
	t.Helper()
	if err == nil {
		return
	}
	for _, s := range forbidden {
		if strings.Contains(err.Error(), s) {
			t.Fatalf("%q reached the submitter in: %v", s, err)
		}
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

// rejectingTarget starts a target that answers every request with a rejection carrying message,
// the way a sequencer refuses a bad tx.
func rejectingTarget(network *pipeNetwork, message string) string {
	network.t.Helper()
	return network.startTarget(respondWith(network.t, http.StatusOK, func(r *http.Request) string {
		return sequencerRejects(decodeRequest(network.t, r).ID, errors.New(message))
	}))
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

// callRecord remembers the JSON-RPC methods a target was asked, and how many held requests the
// client gave up on, so a test can check whether the target was reached and whether a
// cancellation reached it. The target is started with one of the handlers below.
type callRecord struct {
	t *testing.T

	mutex   sync.Mutex
	methods []string
	aborted int
}

func newCallRecord(t *testing.T) *callRecord {
	t.Helper()
	return &callRecord{t: t}
}

func (r *callRecord) record(method string) {
	r.mutex.Lock()
	r.methods = append(r.methods, method)
	r.mutex.Unlock()
}

// answering returns a handler that records each request's method and answers with the reply
// answer builds for the request's id.
func (r *callRecord) answering(answer func(id json.RawMessage) string) http.Handler {
	return r.answeringAfter(0, answer)
}

// answeringAfter is answering for a slow target: it waits delay on the clock before replying. It
// stops waiting and sends nothing when the client gives up or the server closes, so a test that
// ends early leaves no handler waiting in the bubble.
func (r *callRecord) answeringAfter(delay time.Duration, answer func(id json.RawMessage) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		request := decodeRequest(r.t, req)
		r.record(request.Method)
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-req.Context().Done():
			return
		}
		respondWith(r.t, http.StatusOK, static(answer(request.ID)))(w, req)
	})
}

// heldUntilAborted returns a handler that records each request's method, holds the request until
// the client gives up, and records that abort. It returns on its own at teardown, since closing
// the server ends the request's context.
func (r *callRecord) heldUntilAborted() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.record(decodeRequest(r.t, req).Method)
		<-req.Context().Done()
		r.mutex.Lock()
		r.aborted++
		r.mutex.Unlock()
	})
}

// calls returns the JSON-RPC methods the target has answered, in order.
func (r *callRecord) calls() []string {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return append([]string(nil), r.methods...)
}

// aborts returns how many held requests the client gave up on.
func (r *callRecord) aborts() int {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.aborted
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
