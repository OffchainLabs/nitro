// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package wsbroadcastserver

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsflate"
	"github.com/mailru/easygo/netpoll"

	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/broadcaster/backlog"
	m "github.com/offchainlabs/nitro/broadcaster/message"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

var errContextDone = errors.New("context done")

type message struct {
	data           []byte
	sequenceNumber *arbutil.MessageIndex
}

type ClientConnectionAction struct {
	cc     *ClientConnection
	create bool
}

// ClientConnection represents client connection.
type ClientConnection struct {
	stopwaiter.StopWaiter

	ioMutex  sync.Mutex
	conn     net.Conn
	creation time.Time
	clientIp net.IP

	desc            *netpoll.Desc
	Name            string
	clientAction    chan ClientConnectionAction
	requestedSeqNum arbutil.MessageIndex
	LastSentSeqNum  atomic.Uint64
	sentAny         atomic.Bool

	lastHeardUnix atomic.Int64
	closed        atomic.Bool // set by the ClientManager once the connection has been torn down
	out           chan message
	backlog       backlog.Backlog
	registered    chan bool
	backlogSent   bool

	compression bool
	flateReader *wsflate.Reader

	delay time.Duration
}

func NewClientConnection(
	conn net.Conn,
	desc *netpoll.Desc,
	clientAction chan ClientConnectionAction,
	requestedSeqNum arbutil.MessageIndex,
	connectingIP net.IP,
	compression bool,
	maxSendQueue int,
	delay time.Duration,
	bklg backlog.Backlog,
) *ClientConnection {
	clientConnection := &ClientConnection{
		conn:            conn,
		clientIp:        connectingIP,
		desc:            desc,
		creation:        time.Now(),
		Name:            fmt.Sprintf("%s@%s-%d", connectingIP, conn.RemoteAddr(), rand.Intn(10)),
		clientAction:    clientAction,
		requestedSeqNum: requestedSeqNum,
		out:             make(chan message, maxSendQueue),
		compression:     compression,
		flateReader:     NewFlateReader(),
		delay:           delay,
		backlog:         bklg,
		registered:      make(chan bool, 1),
		backlogSent:     false,
	}
	clientConnection.lastHeardUnix.Store(time.Now().Unix())
	return clientConnection
}

// nextSeqNum is the first sequence number the client has not been sent. Until something has been
// sent it is the client's requested sequence number, since LastSentSeqNum's zero value would
// otherwise read as "message 0 already sent".
func (cc *ClientConnection) nextSeqNum() uint64 {
	if !cc.sentAny.Load() {
		return uint64(cc.requestedSeqNum)
	}
	return cc.LastSentSeqNum.Load() + 1
}

func (cc *ClientConnection) markSent(end uint64) {
	cc.LastSentSeqNum.Store(end)
	cc.sentAny.Store(true)
}

func (cc *ClientConnection) Age() time.Duration {
	return time.Since(cc.creation)
}

func (cc *ClientConnection) Compression() bool {
	return cc.compression
}

// Register sends the ClientConnection to be registered with the ClientManager.
func (cc *ClientConnection) Register() {
	cc.clientAction <- ClientConnectionAction{
		cc:     cc,
		create: true,
	}
}

// Remove sends the ClientConnection to be removed from the ClientManager.
func (cc *ClientConnection) Remove() {
	cc.clientAction <- ClientConnectionAction{
		cc:     cc,
		create: false,
	}
}

func (cc *ClientConnection) writeBacklog(ctx context.Context, segment backlog.BacklogSegment, start uint64) error {
	var prevSegment backlog.BacklogSegment
	isFirstSegment := true
	for !backlog.IsBacklogSegmentNil(segment) {
		// must get the next segment before the messages to be sent are
		// retrieved ensures another segment is not added in between calls.
		prevSegment = segment
		segment = segment.Next()

		select {
		case <-ctx.Done():
			return errContextDone
		default:
		}

		msgs := prevSegment.Messages()
		if isFirstSegment && prevSegment.Contains(start) {
			requestedIdx := start - prevSegment.Start()
			// This might be false if messages were added after we fetched the segment's messages
			if uint64(len(msgs)) >= requestedIdx {
				msgs = msgs[requestedIdx:]
			}
		}
		if len(msgs) == 0 {
			break
		}
		isFirstSegment = false
		bm := &m.BroadcastMessage{
			Version:  m.V1,
			Messages: msgs,
		}
		err := cc.writeBroadcastMessage(bm)
		if err != nil {
			return err
		}

		// do not use prevSegment.End() method, must figure out the last
		// sequence number from the messages that were actually sent in case
		// more messages are added.
		end := uint64(msgs[len(msgs)-1].SequenceNumber)
		cc.markSent(end)
		log.Debug("segment sent to client", "client", cc.Name, "sentCount", len(bm.Messages), "lastSentSeqNum", end)
	}
	return nil
}

// writeBacklogGap sends the messages appended to the backlog after the snapshot in Start and
// before registration, which reach neither the snapshot nor the out channel.
func (cc *ClientConnection) writeBacklogGap(ctx context.Context) error {
	tail := cc.backlog.Tail()
	if backlog.IsBacklogSegmentNil(tail) || len(tail.Messages()) == 0 {
		return nil
	}
	start := cc.nextSeqNum()
	if start > tail.End() {
		return nil
	}
	segment, err := cc.backlog.Lookup(start)
	if err != nil {
		head := cc.backlog.Head()
		if backlog.IsBacklogSegmentNil(head) || start >= head.Start() {
			// Still being appended, so not indexed yet. Broadcasts after registration arrive on
			// cc.out, and the catch-up on the first live message covers the rest.
			log.Debug("skipping backlog catch-up after registration", "client", cc.Name, "start", start, "err", err)
			return nil
		}
		log.Debug("backlog starts above the client's position, sending from the head", "client", cc.Name, "start", start, "head", head.Start())
		segment = head
	}
	return cc.writeBacklog(ctx, segment, start)
}

// backlogChunkSize bounds one backlog Get and write. It is a fixed size rather than the node's
// configured segment limit, because Get spans segments and the bound only caps the round trip.
var backlogChunkSize = uint64(backlog.DefaultConfig.SegmentLimit)

func nextChunkEnd(start, end uint64) uint64 {
	if end-start+1 > backlogChunkSize {
		return start + backlogChunkSize - 1
	}
	return end
}

func (cc *ClientConnection) writeBroadcastMessage(bm *m.BroadcastMessage) error {
	notCompressed, compressed, err := serializeMessage(bm, !cc.compression, cc.compression)
	if err != nil {
		return err
	}

	var data []byte
	if cc.compression {
		data = compressed.Bytes()
	} else {
		data = notCompressed.Bytes()
	}
	err = cc.writeRaw(data)
	if err != nil {
		return err
	}
	return nil
}

func (cc *ClientConnection) Start(parentCtx context.Context) {
	cc.StopWaiter.Start(parentCtx, cc)
	cc.LaunchThread(func(ctx context.Context) {
		// A delay may be configured, ensures the Broadcaster delays before any
		// messages are sent to the client. The ClientConnection has not been
		// registered so the out channel filling is not a concern.
		if cc.delay != 0 {
			t := time.NewTimer(cc.delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}

		// Send the current backlog before registering the ClientConnection in
		// case the backlog is very large
		segment := cc.backlog.Head()
		if !backlog.IsBacklogSegmentNil(segment) && segment.Start() < uint64(cc.requestedSeqNum) {
			// A zero end means unknown rather than zero: Append publishes the
			// tail segment before appending to it, so it reads as empty in
			// that window. Messages appended after this read are covered by
			// the catch up below.
			var backlogEnd uint64
			if tail := cc.backlog.Tail(); !backlog.IsBacklogSegmentNil(tail) {
				backlogEnd = tail.End()
			}

			if backlogEnd != 0 && uint64(cc.requestedSeqNum) > backlogEnd {
				// Nothing is recorded as sent. While sentAny is false nextSeqNum returns
				// the requested number, which is what stops the catch up below treating
				// the whole backlog as a gap.
				log.Debug("client requested sequence number after the end of the backlog, no backlog to send", "client", cc.Name, "requestedSeqNum", cc.requestedSeqNum, "backlogEnd", backlogEnd)
				segment = nil
			} else if s, err := cc.backlog.Lookup(uint64(cc.requestedSeqNum)); err != nil {
				logWarn(err, "error finding requested sequence number in backlog: sending the entire backlog instead")
			} else {
				segment = s
			}
		}
		err := cc.writeBacklog(ctx, segment, uint64(cc.requestedSeqNum))
		if errors.Is(err, errContextDone) {
			return
		} else if err != nil {
			logWarn(err, "error writing messages from backlog")
			cc.Remove()
			return
		}

		cc.Register()
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-cc.registered:
			timer.Stop()
			log.Debug("ClientConnection registered with ClientManager", "client", cc.Name)
		case <-timer.C:
			log.Error("timed out waiting for ClientConnection to register with ClientManager", "client", cc.Name)
		}

		err = cc.writeBacklogGap(ctx)
		if errors.Is(err, errContextDone) {
			return
		} else if err != nil {
			logWarn(err, "error writing messages broadcast before registration from backlog")
			cc.Remove()
			return
		}

		// broadcast any new messages sent to the out channel
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-cc.out:
				if msg.sequenceNumber != nil && cc.sentAny.Load() && uint64(*msg.sequenceNumber) <= cc.LastSentSeqNum.Load() {
					log.Debug("client has already sent message with this sequence number, skipping the message", "client", cc.Name, "sequence number", *msg.sequenceNumber)
					continue
				}

				if !cc.backlogSent && msg.sequenceNumber != nil {
					start := cc.nextSeqNum()
					if head := cc.backlog.Head(); !backlog.IsBacklogSegmentNil(head) && start < head.Start() {
						log.Debug("backlog starts above the client's position, sending from the head", "client", cc.Name, "start", start, "head", head.Start())
						start = head.Start()
					}
					if uint64(*msg.sequenceNumber) > start {
						catchupSeqNum := uint64(*msg.sequenceNumber) - 1
						for start <= catchupSeqNum {
							select {
							case <-ctx.Done():
								return
							default:
							}
							chunkEnd := nextChunkEnd(start, catchupSeqNum)
							bm, err := cc.backlog.Get(start, chunkEnd)
							if err != nil {
								// Get fails rather than moving start when a confirm pruned the whole chunk.
								if head := cc.backlog.Head(); !backlog.IsBacklogSegmentNil(head) && start < head.Start() {
									log.Warn("backlog pruned past the catch-up position, sending from the head", "client", cc.Name, "start", start, "head", head.Start())
									start = head.Start()
									continue
								}
								logWarn(err, fmt.Sprintf("error reading messages %d to %d from backlog", start, chunkEnd))
								cc.Remove()
								return
							}
							if len(bm.Messages) == 0 {
								logWarn(errors.New("empty read"), fmt.Sprintf("error reading messages %d to %d from backlog", start, chunkEnd))
								cc.Remove()
								return
							}
							// Get moves start up to the head and still reports success.
							if first := uint64(bm.Messages[0].SequenceNumber); first != start {
								log.Warn("backlog pruned past the catch-up position, sending from the head", "client", cc.Name, "start", start, "head", first)
							}

							err = cc.writeBroadcastMessage(bm)
							if err != nil {
								logWarn(err, fmt.Sprintf("error writing messages %d to %d from backlog", start, chunkEnd))
								cc.Remove()
								return
							}
							cc.markSent(uint64(bm.Messages[len(bm.Messages)-1].SequenceNumber))
							start = cc.nextSeqNum()
						}
					}
					cc.backlogSent = true
				}

				err := cc.writeRaw(msg.data)
				if err != nil {
					logWarn(err, "error writing data to client")
					cc.Remove()
					return
				}
			}
		}
	})
}

// Registered is used by the ClientManager to indicate that ClientConnection
// has been registered with the ClientManager
func (cc *ClientConnection) Registered() {
	cc.registered <- true
}

func (cc *ClientConnection) StopOnly() {
	// Ignore errors from conn.Close since we are just shutting down
	_ = cc.conn.Close()
	// Also stop if not started yet: a later Start will then immediately cancel
	// its context, so the client thread cannot outlive a connection that was
	// already torn down.
	cc.StopWaiter.StopOnly()
}

func (cc *ClientConnection) RequestedSeqNum() arbutil.MessageIndex {
	return cc.requestedSeqNum
}

func (cc *ClientConnection) GetLastHeard() time.Time {
	return time.Unix(cc.lastHeardUnix.Load(), 0)
}

// Receive reads next message from client's underlying connection.
// It blocks until full message received.
func (cc *ClientConnection) Receive(ctx context.Context, timeout time.Duration) ([]byte, ws.OpCode, error) {
	msg, op, err := cc.readRequest(ctx, timeout)
	if err != nil {
		_ = cc.conn.Close()
		return nil, op, err
	}

	return msg, op, err
}

// readRequest reads json-rpc request from connection.
func (cc *ClientConnection) readRequest(ctx context.Context, timeout time.Duration) ([]byte, ws.OpCode, error) {
	cc.ioMutex.Lock()
	defer cc.ioMutex.Unlock()

	cc.lastHeardUnix.Store(time.Now().Unix())

	var data []byte
	var opCode ws.OpCode
	var err error
	data, opCode, err = ReadData(ctx, cc.conn, nil, timeout, ws.StateServerSide, cc.compression, cc.flateReader)
	return data, opCode, err
}

func (cc *ClientConnection) writeRaw(p []byte) error {
	cc.ioMutex.Lock()
	defer cc.ioMutex.Unlock()

	_, err := cc.conn.Write(p)

	return err
}

func (cc *ClientConnection) Ping() error {
	cc.ioMutex.Lock()
	defer cc.ioMutex.Unlock()
	_, err := cc.conn.Write(ws.CompiledPing)
	if err != nil {
		return err
	}

	return nil
}
