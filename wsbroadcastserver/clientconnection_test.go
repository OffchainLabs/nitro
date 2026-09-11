// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package wsbroadcastserver

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/gobwas/ws"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/broadcaster/backlog"
	m "github.com/offchainlabs/nitro/broadcaster/message"
)

// startTestClientConnection runs a ClientConnection over a net.Pipe with no ClientManager, so the
// test decides when registration completes relative to backlog appends and live messages.
func startTestClientConnection(t *testing.T, ctx context.Context, bklg backlog.Backlog, requestedSeqNum arbutil.MessageIndex) (*ClientConnection, net.Conn, chan ClientConnectionAction) {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() {
		_ = serverConn.Close()
		_ = clientConn.Close()
	})
	actions := make(chan ClientConnectionAction, 4)
	cc := NewClientConnection(serverConn, nil, actions, requestedSeqNum, net.IPv4(127, 0, 0, 1), false, 10, 0, bklg)
	cc.Start(ctx)
	return cc, clientConn, actions
}

func sequenceNumberRange(first, last arbutil.MessageIndex) []arbutil.MessageIndex {
	var seqNums []arbutil.MessageIndex
	for i := first; i <= last; i++ {
		seqNums = append(seqNums, i)
	}
	return seqNums
}

func awaitRegisterAction(t *testing.T, actions chan ClientConnectionAction) {
	t.Helper()
	select {
	case action := <-actions:
		if !action.create {
			t.Fatal("expected a register action, got a remove")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ClientConnection never asked to register")
	}
}

func liveMessage(t *testing.T, bm *m.BroadcastMessage) message {
	t.Helper()
	notCompressed, _, err := serializeMessage(bm, true, false)
	if err != nil {
		t.Fatal(err)
	}
	return message{data: notCompressed.Bytes(), sequenceNumber: &bm.Messages[0].SequenceNumber}
}

func readSequenceNumbers(t *testing.T, ctx context.Context, conn net.Conn, count int) []arbutil.MessageIndex {
	t.Helper()
	var got []arbutil.MessageIndex
	for len(got) < count {
		data, _, err := ReadData(ctx, conn, nil, 2*time.Second, ws.StateClientSide, false, nil)
		if err != nil {
			t.Fatalf("received %v, then: %v", got, err)
		}
		var bm m.BroadcastMessage
		if err := json.Unmarshal(data, &bm); err != nil {
			t.Fatal(err)
		}
		for _, msg := range bm.Messages {
			got = append(got, msg.SequenceNumber)
		}
	}
	return got
}

func expectSequenceNumbers(t *testing.T, got []arbutil.MessageIndex, want ...arbutil.MessageIndex) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func newTestBacklog() backlog.Backlog {
	return backlog.NewBacklog(func() *backlog.Config { return &backlog.DefaultTestConfig })
}

// emptyTailBacklogSegment is a BacklogSegment with no messages, standing in for the tail segment
// that briefly exists between Append storing a new segment and appending its first message to it.
type emptyTailBacklogSegment struct{}

func (emptyTailBacklogSegment) Start() uint64                       { return 0 }
func (emptyTailBacklogSegment) End() uint64                         { return 0 }
func (emptyTailBacklogSegment) Next() backlog.BacklogSegment        { return nil }
func (emptyTailBacklogSegment) Contains(uint64) bool                { return false }
func (emptyTailBacklogSegment) Messages() []*m.BroadcastFeedMessage { return nil }
func (emptyTailBacklogSegment) Get(uint64, uint64) ([]*m.BroadcastFeedMessage, error) {
	panic("emptyTailBacklogSegment.Get must not be called")
}

// emptyTailBacklog is a Backlog whose Tail is an emptyTailBacklogSegment. Everything the catch-up
// would reach past the empty-tail guard panics, so a test proves the guard ran rather than that
// some other error path was taken.
type emptyTailBacklog struct{}

func (emptyTailBacklog) Head() backlog.BacklogSegment {
	panic("emptyTailBacklog.Head must not be called for an empty tail segment")
}
func (emptyTailBacklog) Tail() backlog.BacklogSegment     { return emptyTailBacklogSegment{} }
func (emptyTailBacklog) Append(*m.BroadcastMessage) error { return nil }
func (emptyTailBacklog) Get(uint64, uint64) (*m.BroadcastMessage, error) {
	panic("emptyTailBacklog.Get must not be called for an empty tail segment")
}
func (emptyTailBacklog) Count() uint64 { return 0 }
func (emptyTailBacklog) Lookup(uint64) (backlog.BacklogSegment, error) {
	return nil, errors.New("not found")
}

func TestWriteBacklogGapSkipsEmptyTailSegment(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer func() { _ = serverConn.Close() }()
	defer func() { _ = clientConn.Close() }()

	cc := NewClientConnection(serverConn, nil, nil, 0, net.IPv4(127, 0, 0, 1), false, 10, 0, emptyTailBacklog{})

	if err := cc.writeBacklogGap(context.Background()); err != nil {
		t.Fatalf("expected nil error for an empty tail segment, got %v", err)
	}
}

func TestClientConnectionSendsFirstLiveMessage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bklg := newTestBacklog()
	cc, clientConn, actions := startTestClientConnection(t, ctx, bklg, 0)
	awaitRegisterAction(t, actions)
	cc.Registered()

	bm := m.CreateDummyBroadcastMessage([]arbutil.MessageIndex{0})
	if err := bklg.Append(bm); err != nil {
		t.Fatal(err)
	}
	cc.out <- liveMessage(t, bm)

	expectSequenceNumbers(t, readSequenceNumbers(t, ctx, clientConn, 1), 0)
}

func TestClientConnectionSendsMessagesBroadcastBeforeRegistration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bklg := newTestBacklog()
	cc, clientConn, actions := startTestClientConnection(t, ctx, bklg, 0)
	awaitRegisterAction(t, actions)

	if err := bklg.Append(m.CreateDummyBroadcastMessage([]arbutil.MessageIndex{0, 1})); err != nil {
		t.Fatal(err)
	}
	cc.Registered()

	expectSequenceNumbers(t, readSequenceNumbers(t, ctx, clientConn, 2), 0, 1)
}

// A request past the end of the backlog records that end as last sent without sending anything,
// so it has to set sentAny with it or the dedup treats every sequence number as still unsent.
func TestClientConnectionRequestPastBacklogEndSkipsOlderMessages(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bklg := newTestBacklog()
	if err := bklg.Append(m.CreateDummyBroadcastMessage(sequenceNumberRange(0, 2))); err != nil {
		t.Fatal(err)
	}
	cc, clientConn, actions := startTestClientConnection(t, ctx, bklg, 10)
	awaitRegisterAction(t, actions)
	cc.Registered()

	cc.out <- liveMessage(t, m.CreateDummyBroadcastMessage([]arbutil.MessageIndex{2}))
	cc.out <- liveMessage(t, m.CreateDummyBroadcastMessage([]arbutil.MessageIndex{3}))

	expectSequenceNumbers(t, readSequenceNumbers(t, ctx, clientConn, 1), 3)
}

func TestClientConnectionCatchesUpFromFirstMessage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bklg := newTestBacklog()
	cc, clientConn, actions := startTestClientConnection(t, ctx, bklg, 0)
	awaitRegisterAction(t, actions)

	if err := bklg.Append(m.CreateDummyBroadcastMessage([]arbutil.MessageIndex{0, 1})); err != nil {
		t.Fatal(err)
	}
	cc.Registered()
	bm := m.CreateDummyBroadcastMessage([]arbutil.MessageIndex{2})
	if err := bklg.Append(bm); err != nil {
		t.Fatal(err)
	}
	cc.out <- liveMessage(t, bm)

	expectSequenceNumbers(t, readSequenceNumbers(t, ctx, clientConn, 3), 0, 1, 2)
}

// A client that asked for nothing in particular gets sequence number 0, which is far below the
// first message of a backlog that started filling at 5000.
func TestClientConnectionCatchesUpFromBacklogStartingAboveRequested(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bklg := newTestBacklog()
	cc, clientConn, actions := startTestClientConnection(t, ctx, bklg, 0)
	awaitRegisterAction(t, actions)

	seqNums := sequenceNumberRange(5000, 5100)
	if err := bklg.Append(m.CreateDummyBroadcastMessage(seqNums)); err != nil {
		t.Fatal(err)
	}
	cc.Registered()

	expectSequenceNumbers(t, readSequenceNumbers(t, ctx, clientConn, len(seqNums)), seqNums...)
}

func TestClientConnectionCatchesUpFromRequestedSeqNumMidSegment(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bklg := newTestBacklog()
	// 5050 is the last of the three messages in its segment, so the first segment sent is trimmed
	// to a single message.
	cc, clientConn, actions := startTestClientConnection(t, ctx, bklg, 5050)
	awaitRegisterAction(t, actions)

	if err := bklg.Append(m.CreateDummyBroadcastMessage(sequenceNumberRange(5000, 5100))); err != nil {
		t.Fatal(err)
	}
	cc.Registered()

	want := sequenceNumberRange(5050, 5100)
	expectSequenceNumbers(t, readSequenceNumbers(t, ctx, clientConn, len(want)), want...)
}

// nilTailBacklog reports no tail, so writeBacklogGap declines to send and the first live message
// has to drive the catch-up on its own.
type nilTailBacklog struct{ backlog.Backlog }

func (nilTailBacklog) Tail() backlog.BacklogSegment { return nil }

func TestClientConnectionCatchesUpOnFirstLiveMessageAboveRequested(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bklg := newTestBacklog()
	cc, clientConn, actions := startTestClientConnection(t, ctx, nilTailBacklog{bklg}, 0)
	awaitRegisterAction(t, actions)

	if err := bklg.Append(m.CreateDummyBroadcastMessage(sequenceNumberRange(5000, 5100))); err != nil {
		t.Fatal(err)
	}
	live := m.CreateDummyBroadcastMessage([]arbutil.MessageIndex{5101})
	if err := bklg.Append(live); err != nil {
		t.Fatal(err)
	}
	cc.Registered()
	cc.out <- liveMessage(t, live)

	want := sequenceNumberRange(5000, 5101)
	expectSequenceNumbers(t, readSequenceNumbers(t, ctx, clientConn, len(want)), want...)
}
