// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package broadcastclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gobwas/ws"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/broadcaster"
	"github.com/offchainlabs/nitro/broadcaster/message"
	"github.com/offchainlabs/nitro/util"
	"github.com/offchainlabs/nitro/util/contracts"
	"github.com/offchainlabs/nitro/util/signature"
	"github.com/offchainlabs/nitro/util/testhelpers"
	"github.com/offchainlabs/nitro/wsbroadcastserver"
)

func feedMessage(t *testing.T, b *broadcaster.Broadcaster, seqNum arbutil.MessageIndex) []*message.BroadcastFeedMessage {
	msg := arbostypes.MessageWithMetadataAndBlockInfo{
		MessageWithMeta: arbostypes.EmptyTestMessageWithMetadata,
		BlockHash:       nil,
		BlockMetadata:   nil,
	}
	broadcastMsg, err := b.NewBroadcastFeedMessage(msg, seqNum)
	Require(t, err)
	return []*message.BroadcastFeedMessage{broadcastMsg}
}

func TestReceiveMessages(t *testing.T) {
	t.Parallel()
	t.Run("withoutCompression", func(t *testing.T) {
		testReceiveMessages(t, false, false, false, false)
	})
	t.Run("withServerOptionalCompression", func(t *testing.T) {
		testReceiveMessages(t, true, true, false, false)
	})
	t.Run("withServerOnlyCompression", func(t *testing.T) {
		testReceiveMessages(t, false, true, false, false)
	})
	t.Run("withClientOnlyCompression", func(t *testing.T) {
		testReceiveMessages(t, true, false, false, false)
	})
	t.Run("withRequiredCompression", func(t *testing.T) {
		testReceiveMessages(t, true, true, true, false)
	})
	t.Run("withRequiredCompressionButClientDisabled", func(t *testing.T) {
		testReceiveMessages(t, false, true, true, true)
	})
}

func testReceiveMessages(t *testing.T, clientCompression bool, serverCompression bool, serverRequire bool, expectNoMessagesReceived bool) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	broadcasterConfig := wsbroadcastserver.DefaultTestBroadcasterConfig
	broadcasterConfig.EnableCompression = serverCompression
	broadcasterConfig.RequireCompression = serverRequire

	messageCount := 1000
	clientCount := 2
	chainId := uint64(9742)

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	feedErrChan := make(chan error, 10)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &broadcasterConfig }, chainId, feedErrChan, dataSigner)

	Require(t, b.Initialize())
	Require(t, b.Start(ctx))
	defer b.StopAndWait()

	config := DefaultTestConfig
	config.EnableCompression = clientCompression
	var wg sync.WaitGroup
	var expectedCount int
	if expectNoMessagesReceived {
		expectedCount = 0
	} else {
		expectedCount = messageCount
	}
	for i := 0; i < clientCount; i++ {
		startMakeBroadcastClient(ctx, t, config, b.ListenerAddr(), i, expectedCount, chainId, &wg, &sequencerAddr)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		msgCount := arbutil.MessageIndex(messageCount) // #nosec G115
		for i := range msgCount {
			msg := arbostypes.MessageWithMetadataAndBlockInfo{
				MessageWithMeta: arbostypes.EmptyTestMessageWithMetadata,
				BlockHash:       nil,
				BlockMetadata:   nil,
			}
			broadcastMsg, err := b.NewBroadcastFeedMessage(msg, i)
			if err != nil {
				if ctx.Err() == nil {
					t.Errorf("NewBroadcastFeedMessage failed at index %d: %v", i, err)
				}
				cancel()
				return
			}
			if err := b.BroadcastFeedMessages([]*message.BroadcastFeedMessage{broadcastMsg}); err != nil {
				if ctx.Err() == nil {
					t.Errorf("BroadcastFeedMessages failed at index %d: %v", i, err)
				}
				cancel()
				return
			}
		}
	}()

	wg.Wait()

}

type dummyTransactionStreamer struct {
	messageReceiver chan message.BroadcastFeedMessage
	chainId         uint64
	sequencerAddr   *common.Address
}

func newDummyTransactionStreamer(chainId uint64, sequencerAddr *common.Address) *dummyTransactionStreamer {
	return &dummyTransactionStreamer{
		messageReceiver: make(chan message.BroadcastFeedMessage),
		chainId:         chainId,
		sequencerAddr:   sequencerAddr,
	}
}

func (ts *dummyTransactionStreamer) AddBroadcastMessages(feedMessages []*message.BroadcastFeedMessage) error {
	for _, feedMessage := range feedMessages {
		ts.messageReceiver <- *feedMessage
	}
	return nil
}

// StopAndWait alone can hang while the reader blocks on messageReceiver.
func stopClientDraining(broadcastClient *BroadcastClient, ts *dummyTransactionStreamer) {
	drained := make(chan struct{})
	go func() {
		for {
			select {
			case <-ts.messageReceiver:
			case <-drained:
				return
			}
		}
	}()
	broadcastClient.StopAndWait()
	close(drained)
}

func newTestBroadcastClient(config Config, listenerAddress net.Addr, chainId uint64, currentMessageCount arbutil.MessageIndex, txStreamer TransactionStreamerInterface, confirmedSequenceNumberListener chan arbutil.MessageIndex, feedErrChan chan error, validAddr *common.Address, t *testing.T) (*BroadcastClient, error) {
	t.Helper()
	port := testhelpers.AddrTCPPort(listenerAddress, t)
	var av contracts.AddressVerifierInterface
	if validAddr != nil {
		config.Verify.AcceptSequencer = true
		av = contracts.NewMockAddressVerifier(*validAddr)
	} else {
		config.Verify.AcceptSequencer = false
	}
	return NewBroadcastClient(func() *Config { return &config }, fmt.Sprintf("ws://127.0.0.1:%d/", port), chainId, currentMessageCount, txStreamer, confirmedSequenceNumberListener, feedErrChan, av, func(_ int32) {}, false)
}

func startMakeBroadcastClient(ctx context.Context, t *testing.T, clientConfig Config, addr net.Addr, index int, expectedCount int, chainId uint64, wg *sync.WaitGroup, sequencerAddr *common.Address) {
	ts := newDummyTransactionStreamer(chainId, sequencerAddr)
	feedErrChan := make(chan error, 10)
	broadcastClient, err := newTestBroadcastClient(
		clientConfig,
		addr,
		chainId,
		0,
		ts,
		nil,
		feedErrChan,
		sequencerAddr,
		t,
	)
	Require(t, err)
	broadcastClient.Start(ctx)
	messageCount := 0

	wg.Add(1)

	go func() {
		defer wg.Done()
		defer stopClientDraining(broadcastClient, ts)
		var timeout time.Duration
		if expectedCount == 0 {
			timeout = 1 * time.Second
		} else {
			timeout = 60 * time.Second
		}
		for {
			gotMsg := false
			timer := time.NewTimer(timeout)
			select {
			case <-ts.messageReceiver:
				messageCount++
				gotMsg = true
			case <-timer.C:
			case <-ctx.Done():
			case err := <-feedErrChan:
				t.Error(err)
				return
			}
			timer.Stop()
			if (!gotMsg && expectedCount > 0) || (gotMsg && expectedCount == 0) {
				t.Errorf("Client %d expected %d messages, got %d messages\n", index, expectedCount, messageCount)
				return
			}

			if messageCount == expectedCount {
				return
			}
		}
	}()

}

func TestServerClientDisconnect(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	config.Ping = 1 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	chainId := uint64(8742)
	feedErrChan := make(chan error, 10)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &config }, chainId, feedErrChan, dataSigner)

	Require(t, b.Initialize())
	Require(t, b.Start(ctx))
	defer b.StopAndWait()

	ts := newDummyTransactionStreamer(chainId, nil)
	broadcastClient, err := newTestBroadcastClient(
		DefaultTestConfig,
		b.ListenerAddr(),
		chainId,
		0,
		ts,
		nil,
		feedErrChan,
		&sequencerAddr,
		t,
	)
	Require(t, err)
	broadcastClient.Start(ctx)

	t.Log("broadcasting seq 0 message")
	err = b.BroadcastFeedMessages(feedMessage(t, b, 0))
	Require(t, err)

	// Wait for client to receive batch to ensure it is connected
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case err := <-feedErrChan:
		t.Errorf("Broadcaster error: %s\n", err.Error())
	case receivedMsg := <-ts.messageReceiver:
		t.Logf("Received Message, Sequence Message: %v\n", receivedMsg)
	case <-timer.C:
		t.Fatal("Client did not receive batch item")
	}

	stopClientDraining(broadcastClient, ts)

	disconnectTimer := time.NewTimer(5 * time.Second)
	defer disconnectTimer.Stop()
	for {
		if b.ClientCount() == 0 {
			break
		}

		select {
		case err := <-feedErrChan:
			t.Errorf("Broadcaster error: %s\n", err.Error())
		case <-disconnectTimer.C:
			t.Fatal("Client was not disconnected")
		default:
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestBroadcastClientConfirmedMessage(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	config.Ping = 1 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	chainId := uint64(8742)
	feedErrChan := make(chan error, 10)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &config }, chainId, feedErrChan, dataSigner)

	Require(t, b.Initialize())
	Require(t, b.Start(ctx))
	defer b.StopAndWait()

	confirmedSequenceNumberListener := make(chan arbutil.MessageIndex, 10)
	ts := newDummyTransactionStreamer(chainId, nil)
	broadcastClient, err := newTestBroadcastClient(
		DefaultTestConfig,
		b.ListenerAddr(),
		chainId,
		0,
		ts,
		confirmedSequenceNumberListener,
		feedErrChan,
		&sequencerAddr,
		t,
	)
	Require(t, err)
	broadcastClient.Start(ctx)

	t.Log("broadcasting seq 0 message")
	err = b.BroadcastFeedMessages(feedMessage(t, b, 0))
	Require(t, err)

	// Wait for client to receive batch to ensure it is connected
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case err := <-feedErrChan:
		t.Errorf("Broadcaster error: %s\n", err.Error())
	case receivedMsg := <-ts.messageReceiver:
		t.Logf("Received Message, Sequence Message: %v\n", receivedMsg)
	case <-timer.C:
		t.Fatal("Client did not receive batch item")
	}

	// A confirm isn't in the backlog, so only a registered client receives it.
	awaitClientCount(t, b, 1, 10*time.Second)
	confirmNumber := arbutil.MessageIndex(42)
	b.Confirm(42)

	// Wait for client to receive confirm message
	timer2 := time.NewTimer(5 * time.Second)
	defer timer2.Stop()
	select {
	case err := <-feedErrChan:
		t.Errorf("Broadcaster error: %s", err.Error())
	case confirmed := <-confirmedSequenceNumberListener:
		if confirmed == confirmNumber {
			t.Logf("got confirmed: %v", confirmed)
		} else {
			t.Errorf("Incorrect number confirmed: %v, expected: %v", confirmed, confirmNumber)
		}
	case <-timer2.C:
		t.Fatal("Client did not receive confirm message")
	}

	broadcastClient.StopAndWait()
}
func TestServerIncorrectChainId(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	config.Ping = 1 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	chainId := uint64(8742)
	feedErrChan := make(chan error, 10)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &config }, chainId, feedErrChan, dataSigner)

	Require(t, b.Initialize())
	Require(t, b.Start(ctx))
	defer b.StopAndWait()

	ts := newDummyTransactionStreamer(chainId, nil)
	badFeedErrChan := make(chan error, 10)
	badBroadcastClient, err := newTestBroadcastClient(
		DefaultTestConfig,
		b.ListenerAddr(),
		chainId+1,
		0,
		ts,
		nil,
		badFeedErrChan,
		&sequencerAddr,
		t,
	)
	Require(t, err)
	badBroadcastClient.Start(ctx)
	badTimer := time.NewTimer(5 * time.Second)
	select {
	case err := <-feedErrChan:
		// Got unexpected error
		t.Errorf("Unexpected error %v", err)
		badTimer.Stop()
	case err := <-badFeedErrChan:
		if !errors.Is(err, ErrIncorrectChainId) {
			// Got unexpected error
			t.Errorf("Unexpected error %v", err)
		}
		badTimer.Stop()
	case <-badTimer.C:
		t.Fatal("Client channel did not send error as expected")
	}
}

func TestServerMissingChainId(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := wsbroadcastserver.DefaultTestBroadcasterConfig
	settings.Ping = 1 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	chainId := uint64(8742)
	feedErrChan := make(chan error, 10)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &settings }, chainId, feedErrChan, dataSigner)

	header := ws.HandshakeHeaderHTTP(http.Header{
		wsbroadcastserver.HTTPHeaderFeedServerVersion: []string{strconv.Itoa(wsbroadcastserver.FeedServerVersion)},
	})

	Require(t, b.Initialize())
	Require(t, b.StartWithHeader(ctx, header))
	defer b.StopAndWait()

	clientConfig := DefaultTestConfig
	clientConfig.RequireChainId = true

	ts := newDummyTransactionStreamer(chainId, nil)
	badFeedErrChan := make(chan error, 10)
	badBroadcastClient, err := newTestBroadcastClient(
		clientConfig,
		b.ListenerAddr(),
		chainId,
		0,
		ts,
		nil,
		badFeedErrChan,
		&sequencerAddr,
		t,
	)
	Require(t, err)
	badBroadcastClient.Start(ctx)
	badTimer := time.NewTimer(5 * time.Second)
	select {
	case err := <-feedErrChan:
		// Got unexpected error
		t.Errorf("Unexpected error %v", err)
		badTimer.Stop()
	case err := <-badFeedErrChan:
		if !errors.Is(err, ErrMissingChainId) {
			// Got unexpected error
			t.Errorf("Unexpected error %v", err)
		}
		badTimer.Stop()
	case <-badTimer.C:
		t.Fatal("Client channel did not send error as expected")
	}
}

func TestServerIncorrectFeedServerVersion(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := wsbroadcastserver.DefaultTestBroadcasterConfig
	settings.Ping = 1 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	chainId := uint64(8742)
	feedErrChan := make(chan error, 10)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &settings }, chainId, feedErrChan, dataSigner)

	header := ws.HandshakeHeaderHTTP(http.Header{
		wsbroadcastserver.HTTPHeaderChainId:           []string{strconv.FormatUint(chainId, 10)},
		wsbroadcastserver.HTTPHeaderFeedServerVersion: []string{strconv.Itoa(wsbroadcastserver.FeedServerVersion + 1)},
	})

	Require(t, b.Initialize())
	Require(t, b.StartWithHeader(ctx, header))
	defer b.StopAndWait()

	ts := newDummyTransactionStreamer(chainId, nil)
	badFeedErrChan := make(chan error, 10)
	badBroadcastClient, err := newTestBroadcastClient(
		DefaultTestConfig,
		b.ListenerAddr(),
		chainId,
		0,
		ts,
		nil,
		badFeedErrChan,
		&sequencerAddr,
		t,
	)
	Require(t, err)
	badBroadcastClient.Start(ctx)
	badTimer := time.NewTimer(5 * time.Second)
	select {
	case err := <-feedErrChan:
		// Got unexpected error
		t.Errorf("Unexpected error %v", err)
		badTimer.Stop()
	case err := <-badFeedErrChan:
		if !errors.Is(err, ErrIncorrectFeedServerVersion) {
			// Got unexpected error
			t.Errorf("Unexpected error %v", err)
		}
		badTimer.Stop()
	case <-badTimer.C:
		t.Fatal("Client channel did not send error as expected")
	}
}

func TestServerMissingFeedServerVersion(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := wsbroadcastserver.DefaultTestBroadcasterConfig
	settings.Ping = 1 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	chainId := uint64(8742)
	feedErrChan := make(chan error, 10)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &settings }, chainId, feedErrChan, dataSigner)

	header := ws.HandshakeHeaderHTTP(http.Header{
		wsbroadcastserver.HTTPHeaderChainId: []string{strconv.FormatUint(chainId, 10)},
	})

	Require(t, b.Initialize())
	Require(t, b.StartWithHeader(ctx, header))
	defer b.StopAndWait()

	clientConfig := DefaultTestConfig
	clientConfig.RequireFeedVersion = true

	ts := newDummyTransactionStreamer(chainId, nil)
	badFeedErrChan := make(chan error, 10)
	badBroadcastClient, err := newTestBroadcastClient(
		clientConfig,
		b.ListenerAddr(),
		chainId,
		0,
		ts,
		nil,
		badFeedErrChan,
		&sequencerAddr,
		t,
	)
	Require(t, err)
	badBroadcastClient.Start(ctx)
	badTimer := time.NewTimer(5 * time.Second)
	select {
	case err := <-feedErrChan:
		// Got unexpected error
		t.Errorf("Unexpected error %v", err)
		badTimer.Stop()
	case err := <-badFeedErrChan:
		if !errors.Is(err, ErrMissingFeedServerVersion) {
			// Got unexpected error
			t.Errorf("Unexpected error %v", err)
		}
		badTimer.Stop()
	case <-badTimer.C:
		t.Fatal("Client channel did not send error as expected")
	}
}

type accumulatingTransactionStreamer struct {
	mu       sync.Mutex
	messages []*message.BroadcastFeedMessage
}

func (ts *accumulatingTransactionStreamer) AddBroadcastMessages(feedMessages []*message.BroadcastFeedMessage) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.messages = append(ts.messages, feedMessages...)
	return nil
}

func (ts *accumulatingTransactionStreamer) getMessages() []*message.BroadcastFeedMessage {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	result := make([]*message.BroadcastFeedMessage, len(ts.messages))
	copy(result, ts.messages)
	return result
}

// awaitCount waits until at least count messages have been received.
// The timeout is a safety net to prevent the test from hanging.
func (ts *accumulatingTransactionStreamer) awaitCount(t *testing.T, count int, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		if len(ts.getMessages()) >= count {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %d messages, got %d", count, len(ts.getMessages()))
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestInvalidSignatureMessagesAreSkipped(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	chainId := uint64(9742)

	// Trusted key: broadcaster signs with this, client trusts this
	trustedKey, err := crypto.GenerateKey()
	Require(t, err)
	trustedAddr := crypto.PubkeyToAddress(trustedKey.PublicKey)
	trustedSigner := signature.DataSignerFromPrivateKey(trustedKey)

	// Untrusted key: used to create messages with invalid signatures
	untrustedKey, err := crypto.GenerateKey()
	Require(t, err)
	untrustedSigner := signature.DataSignerFromPrivateKey(untrustedKey)

	feedErrChan := make(chan error, 10)
	trustedBroadcaster := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &wsbroadcastserver.DefaultTestBroadcasterConfig }, chainId, feedErrChan, trustedSigner)

	Require(t, trustedBroadcaster.Initialize())
	Require(t, trustedBroadcaster.Start(ctx))
	defer trustedBroadcaster.StopAndWait()

	// Second broadcaster (not started) used only to create messages signed with the untrusted key
	untrustedBroadcaster := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &wsbroadcastserver.DefaultTestBroadcasterConfig }, chainId, make(chan error, 1), untrustedSigner)

	ts := &accumulatingTransactionStreamer{}

	clientFeedErrChan := make(chan error, 10)
	broadcastClient, err := newTestBroadcastClient(
		DefaultTestConfig,
		trustedBroadcaster.ListenerAddr(),
		chainId,
		0,
		ts,
		nil,
		clientFeedErrChan,
		&trustedAddr,
		t,
	)
	Require(t, err)
	broadcastClient.Start(ctx)
	defer broadcastClient.StopAndWait()

	// Batch 1: valid messages (seq 0, 1) - should be delivered.
	// Send seq 0 and wait for it to arrive before sending more, to ensure
	// the client is connected and receiving messages.
	Require(t, trustedBroadcaster.BroadcastFeedMessages(feedMessage(t, trustedBroadcaster, 0)))
	ts.awaitCount(t, 1, 10*time.Second)
	Require(t, trustedBroadcaster.BroadcastFeedMessages(feedMessage(t, trustedBroadcaster, 1)))
	ts.awaitCount(t, 2, 10*time.Second)

	// Batch 2: invalid messages (seq 2, 3) signed with untrusted key - should be skipped.
	Require(t, trustedBroadcaster.BroadcastFeedMessages(feedMessage(t, untrustedBroadcaster, 2)))
	Require(t, trustedBroadcaster.BroadcastFeedMessages(feedMessage(t, untrustedBroadcaster, 3)))

	// Sentinel (seq 2): a valid message that deterministically proves the client has
	// processed and skipped the invalid messages. WebSocket messages are ordered, so the
	// sentinel can only arrive after the invalid ones have been processed (and skipped).
	// Invalid messages don't advance nextSeqNum (stays at 2), so the sentinel is seq 2.
	Require(t, trustedBroadcaster.BroadcastFeedMessages(feedMessage(t, trustedBroadcaster, 2)))
	ts.awaitCount(t, 3, 10*time.Second)

	// Verify: only valid messages were delivered, and all have trusted signatures.
	got := ts.getMessages()
	if len(got) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(got))
	}
	for i, msg := range got {
		if msg.SequenceNumber != arbutil.MessageIndex(i) { // nolint: gosec
			t.Fatalf("message %d: unexpected seq number: %d", i, msg.SequenceNumber)
		}
		hash := msg.SignatureHash(chainId)
		sigPub, err := crypto.SigToPub(hash.Bytes(), msg.Signature)
		Require(t, err)
		signerAddr := crypto.PubkeyToAddress(*sigPub)
		if signerAddr != trustedAddr {
			t.Fatalf("message %d (seq %d): signed by %s, expected trusted signer %s", i, msg.SequenceNumber, signerAddr, trustedAddr)
		}
	}

	// Verify no fatal errors occurred (invalid signatures are non-fatal since NIT-4017)
	select {
	case err := <-clientFeedErrChan:
		t.Fatalf("unexpected fatal feed error: %v", err)
	default:
	}
}

func TestBroadcastClientReconnectsOnServerDisconnect(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	config.Ping = 50 * time.Second
	config.ClientTimeout = 150 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	feedErrChan := make(chan error, 10)
	chainId := uint64(8742)
	b1 := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &config }, chainId, feedErrChan, dataSigner)

	Require(t, b1.Initialize())
	Require(t, b1.Start(ctx))
	defer b1.StopAndWait()

	clientConfig := DefaultTestConfig
	clientConfig.Timeout = 200 * time.Millisecond
	broadcastClient, err := newTestBroadcastClient(
		clientConfig,
		b1.ListenerAddr(),
		chainId,
		0,
		nil,
		nil,
		feedErrChan,
		&sequencerAddr,
		t,
	)
	Require(t, err)
	broadcastClient.Start(ctx)
	defer broadcastClient.StopAndWait()

	// Client set to timeout connection at 200 milliseconds, and server set to send ping every 50 seconds,
	// so at least one timeout/reconnect should happen after 1 seconds
	time.Sleep(1 * time.Second)

	select {
	case err := <-feedErrChan:
		t.Errorf("Broadcaster error: %s\n", err.Error())
	default:
	}

	if broadcastClient.GetDialCount() <= 1 {
		t.Error("Should have redialled after the timeout")
	}
}

func TestBroadcasterSendsCachedMessagesOnClientConnect(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := wsbroadcastserver.DefaultTestBroadcasterConfig
	settings.Ping = 1 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	feedErrChan := make(chan error, 10)
	chainId := uint64(8744)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &settings }, chainId, feedErrChan, dataSigner)

	Require(t, b.Initialize())
	Require(t, b.Start(ctx))
	defer b.StopAndWait()

	err = b.BroadcastFeedMessages(feedMessage(t, b, 0))
	Require(t, err)
	err = b.BroadcastFeedMessages(feedMessage(t, b, 1))
	Require(t, err)
	awaitBacklogCount(t, b, 2, 10*time.Second)

	var clients []*accumulatingTransactionStreamer
	var broadcastClients []*BroadcastClient
	defer func() {
		for _, broadcastClient := range broadcastClients {
			broadcastClient.StopAndWait()
		}
	}()
	for i := 0; i < 2; i++ {
		ts := &accumulatingTransactionStreamer{}
		broadcastClient, err := newTestBroadcastClient(DefaultTestConfig, b.ListenerAddr(), chainId, 0, ts, nil, feedErrChan, &sequencerAddr, t)
		Require(t, err)
		broadcastClient.Start(ctx)
		broadcastClients = append(broadcastClients, broadcastClient)
		clients = append(clients, ts)
	}
	for i, ts := range clients {
		awaitSeqNum(t, ts, 1, feedErrChan, 10*time.Second)
		var got []arbutil.MessageIndex
		for _, msg := range ts.getMessages() {
			got = append(got, msg.SequenceNumber)
		}
		if len(got) != 2 || got[0] != 0 || got[1] != 1 {
			t.Fatalf("client %d: expected messages [0 1], got %v", i, got)
		}
	}

	b.Confirm(0) // remove the first message we generated
	awaitBacklogCount(t, b, 1, 2*time.Second)
	b.Confirm(1)
	awaitBacklogCount(t, b, 0, 2*time.Second)

	select {
	case err := <-feedErrChan:
		t.Fatalf("feed error: %v", err)
	default:
	}
}

// awaitSeqNum waits until a message with the given sequence number arrives.
func awaitSeqNum(t *testing.T, ts *accumulatingTransactionStreamer, seqNum arbutil.MessageIndex, errChan <-chan error, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		for _, msg := range ts.getMessages() {
			if msg.SequenceNumber == seqNum {
				return
			}
		}
		select {
		case err := <-errChan:
			t.Fatalf("feed error while waiting for message with sequence number %d: %v", seqNum, err)
		case <-deadline:
			t.Fatalf("timed out waiting for message with sequence number %d", seqNum)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// awaitBacklogCount waits until the broadcaster's backlog holds count messages.
func awaitBacklogCount(t *testing.T, b *broadcaster.Broadcaster, count int, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		if b.GetCachedMessageCount() == count {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %d messages in the backlog, got %d", count, b.GetCachedMessageCount())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// awaitClientCount waits until count clients have registered with the
// broadcaster. A client only registers once it has been sent the backlog, so
// this also marks the point after which a broadcast reaches it as a live message.
func awaitClientCount(t *testing.T, b *broadcaster.Broadcaster, count int32, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		if b.ClientCount() == count {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %d clients, got %d", count, b.ClientCount())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// TestBroadcasterRequestedSequenceNumber checks which of the cached messages a
// client is sent for the sequence number it requests. One past the end of the
// backlog means the client is already up to date: it must get none of the
// backlog, and must still get the messages that follow.
func TestBroadcasterRequestedSequenceNumber(t *testing.T) {
	t.Parallel()

	// Starts at firstSeqNum rather than 0 so a sequence number before the start
	// of the backlog can be requested.
	const firstSeqNum = 10
	const backlogCount = 5
	const lastSeqNum = firstSeqNum + backlogCount - 1
	const sentinelSeqNum = lastSeqNum + 1

	for _, tc := range []struct {
		name string
		// requestedSeqNum is sent in the Arbitrum-Requested-Sequence-Number
		// header. 0 is what a client omitting the header is treated as sending.
		requestedSeqNum uint64
		// expectedFromBacklog are the sequence numbers expected from the
		// backlog, in order.
		expectedFromBacklog []uint64
	}{
		{
			name:                "noneRequestedSendsEntireBacklog",
			requestedSeqNum:     0,
			expectedFromBacklog: []uint64{10, 11, 12, 13, 14},
		},
		{
			name:                "beforeBacklogStartSendsEntireBacklog",
			requestedSeqNum:     firstSeqNum - 5,
			expectedFromBacklog: []uint64{10, 11, 12, 13, 14},
		},
		{
			name:                "withinBacklogSendsFromRequested",
			requestedSeqNum:     firstSeqNum + 2,
			expectedFromBacklog: []uint64{12, 13, 14},
		},
		{
			name:                "atBacklogEndSendsLastMessage",
			requestedSeqNum:     lastSeqNum,
			expectedFromBacklog: []uint64{14},
		},
		{
			name:                "afterBacklogEndSendsNothing",
			requestedSeqNum:     lastSeqNum + 1,
			expectedFromBacklog: nil,
		},
		{
			name:                "maxUint64SendsNothing",
			requestedSeqNum:     ^uint64(0),
			expectedFromBacklog: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			chainId := uint64(9743)

			privateKey, err := crypto.GenerateKey()
			Require(t, err)
			sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
			dataSigner := signature.DataSignerFromPrivateKey(privateKey)

			settings := wsbroadcastserver.DefaultTestBroadcasterConfig
			feedErrChan := make(chan error, 10)
			b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &settings }, chainId, feedErrChan, dataSigner)
			Require(t, b.Initialize())
			Require(t, b.Start(ctx))
			defer b.StopAndWait()

			// Fill the backlog before the client connects, so the requested
			// sequence number resolves against firstSeqNum to lastSeqNum.
			for seqNum := firstSeqNum; seqNum <= lastSeqNum; seqNum++ {
				// #nosec G115
				Require(t, b.BroadcastFeedMessages(feedMessage(t, b, arbutil.MessageIndex(seqNum))))
			}
			awaitBacklogCount(t, b, backlogCount, 10*time.Second)

			ts := &accumulatingTransactionStreamer{}
			clientFeedErrChan := make(chan error, 10)
			broadcastClient, err := newTestBroadcastClient(
				DefaultTestConfig,
				b.ListenerAddr(),
				chainId,
				arbutil.MessageIndex(tc.requestedSeqNum),
				ts,
				nil,
				clientFeedErrChan,
				&sequencerAddr,
				t,
			)
			Require(t, err)
			broadcastClient.Start(ctx)
			defer broadcastClient.StopAndWait()

			awaitClientCount(t, b, 1, 10*time.Second)

			// A live message sent after the backlog. WebSocket messages are
			// ordered, so waiting for it rather than for a count makes the
			// comparison below deterministic. It also has to arrive at all: a
			// client sent none of the backlog must still get what follows.
			Require(t, b.BroadcastFeedMessages(feedMessage(t, b, sentinelSeqNum)))
			awaitSeqNum(t, ts, sentinelSeqNum, clientFeedErrChan, 10*time.Second)

			expected := append(append([]uint64{}, tc.expectedFromBacklog...), sentinelSeqNum)
			var got []uint64
			for _, msg := range ts.getMessages() {
				got = append(got, uint64(msg.SequenceNumber))
			}
			if len(got) != len(expected) {
				t.Fatalf("requested sequence number %d: expected messages %v, got %v", tc.requestedSeqNum, expected, got)
			}
			for i, seqNum := range expected {
				if got[i] != seqNum {
					t.Fatalf("requested sequence number %d: expected messages %v, got %v", tc.requestedSeqNum, expected, got)
				}
			}

			select {
			case err := <-clientFeedErrChan:
				t.Fatalf("unexpected client feed error: %v", err)
			case err := <-feedErrChan:
				t.Fatalf("unexpected broadcaster error: %v", err)
			default:
			}
		})
	}
}

func Require(t *testing.T, err error, printables ...interface{}) {
	t.Helper()
	testhelpers.RequireImpl(t, err, printables...)
}

// dialWithClientIPHeader starts a broadcaster with the given config and
// attempts a raw websocket handshake sending the given HTTP headers,
// returning the handshake error (nil on success).
func dialWithClientIPHeader(t *testing.T, config wsbroadcastserver.BroadcasterConfig, headers http.Header) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	feedErrChan := make(chan error, 10)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &config }, 8742, feedErrChan, nil)
	Require(t, b.Initialize())
	Require(t, b.Start(ctx))
	defer b.StopAndWait()

	port := testhelpers.AddrTCPPort(b.ListenerAddr(), t)
	dialer := ws.Dialer{
		Header: ws.HandshakeHeaderHTTP(headers),
	}
	conn, _, _, err := dialer.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/", port))
	if conn != nil {
		_ = conn.Close()
	}
	select {
	case ferr := <-feedErrChan:
		t.Errorf("unexpected feed error: %v", ferr)
	default:
	}
	return err
}

func TestClientIPHeaderSpoofedPrivateIPRejected(t *testing.T) {
	t.Parallel()
	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	err := dialWithClientIPHeader(t, config, http.Header{"CF-Connecting-IP": []string{"10.0.0.1"}})
	if !errors.Is(err, ws.StatusError(http.StatusBadRequest)) {
		t.Fatalf("expected handshake rejection with status 400, got %v", err)
	}
}

func TestClientIPHeaderPublicIPAccepted(t *testing.T) {
	t.Parallel()
	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	err := dialWithClientIPHeader(t, config, http.Header{"CF-Connecting-IP": []string{"93.184.216.34"}})
	Require(t, err)
}

func TestClientIPHeaderIgnoredInSocketOnlyMode(t *testing.T) {
	t.Parallel()
	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	config.ClientIPFromSocket = true
	err := dialWithClientIPHeader(t, config, http.Header{"CF-Connecting-IP": []string{"10.0.0.1"}})
	Require(t, err)
}

func TestClientIPConfigMutuallyExclusive(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	config.ClientIPFromSocket = true
	config.ClientIPHeader = "X-Forwarded-For"
	feedErrChan := make(chan error, 10)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &config }, 8742, feedErrChan, nil)
	Require(t, b.Initialize())
	if err := b.Start(ctx); err == nil {
		b.StopAndWait()
		t.Fatal("expected broadcaster start to fail with mutually exclusive client IP config")
	}
}

func TestClientIPHeaderCustomHeader(t *testing.T) {
	t.Parallel()
	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	config.ClientIPHeader = "X-Forwarded-For"
	err := dialWithClientIPHeader(t, config, http.Header{"X-Forwarded-For": []string{"93.184.216.34, 10.0.0.1"}})
	if !errors.Is(err, ws.StatusError(http.StatusBadRequest)) {
		t.Fatalf("expected handshake rejection with status 400, got %v", err)
	}
	// The default header is no longer consulted when a custom one is configured.
	err = dialWithClientIPHeader(t, config, http.Header{"CF-Connecting-IP": []string{"10.0.0.1"}})
	Require(t, err)
}

func startSwitchableProxy(t *testing.T, upstream net.Addr, connLifetime time.Duration) (net.Addr, func(net.Addr), func() int) {
	t.Helper()
	hostPort := func(addr net.Addr) string {
		return fmt.Sprintf("127.0.0.1:%d", testhelpers.AddrTCPPort(addr, t))
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	Require(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	var mu sync.Mutex
	target := hostPort(upstream)
	conns := make(map[net.Conn]struct{})
	go func() {
		for {
			downstream, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			addr := target
			mu.Unlock()
			up, err := net.Dial("tcp", addr)
			if err != nil {
				_ = downstream.Close()
				continue
			}
			mu.Lock()
			conns[downstream] = struct{}{}
			conns[up] = struct{}{}
			mu.Unlock()
			go func() { _, _ = io.Copy(up, downstream); _ = up.Close() }()
			go func() { _, _ = io.Copy(downstream, up); _ = downstream.Close() }()
			if connLifetime > 0 {
				time.AfterFunc(connLifetime, func() { _ = downstream.Close(); _ = up.Close() })
			}
		}
	}()

	setUpstream := func(addr net.Addr) {
		mu.Lock()
		defer mu.Unlock()
		target = hostPort(addr)
	}
	dropConns := func() int {
		mu.Lock()
		defer mu.Unlock()
		dropped := len(conns)
		for conn := range conns {
			_ = conn.Close()
		}
		clear(conns)
		return dropped
	}
	return listener.Addr(), setUpstream, dropConns
}

func TestReaderBacksOffBetweenReconnects(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	config.Ping = 50 * time.Second
	config.ClientTimeout = 150 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	feedErrChan := make(chan error, 10)
	chainId := uint64(8742)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &config }, chainId, feedErrChan, dataSigner)
	Require(t, b.Initialize())
	Require(t, b.Start(ctx))
	defer b.StopAndWait()

	clientConfig := DefaultTestConfig
	clientConfig.Timeout = 200 * time.Millisecond
	broadcastClient, err := newTestBroadcastClient(clientConfig, b.ListenerAddr(), chainId, 0, nil, nil, feedErrChan, &sequencerAddr, t)
	Require(t, err)
	broadcastClient.Start(ctx)
	defer broadcastClient.StopAndWait()

	// Without backoff, 200ms read timeouts would reconnect about 15 times.
	time.Sleep(3 * time.Second)
	select {
	case err := <-feedErrChan:
		t.Fatalf("Broadcaster error: %s", err.Error())
	default:
	}
	if redials := broadcastClient.GetDialCount() - 1; redials < 1 || redials >= 10 {
		t.Errorf("reader reconnected %d times in 3s, want between 1 and 9", redials)
	}
}

func TestReconnectPacesDialsWhileFeedIsDown(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	config.Ping = 100 * time.Millisecond
	config.ClientTimeout = 150 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	feedErrChan := make(chan error, 10)
	chainId := uint64(8742)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &config }, chainId, feedErrChan, dataSigner)
	Require(t, b.Initialize())
	Require(t, b.Start(ctx))
	stopBroadcaster := sync.OnceFunc(b.StopAndWait)
	defer stopBroadcaster()

	clientConfig := DefaultTestConfig
	clientConfig.ReconnectInitialBackoff = 200 * time.Millisecond
	clientConfig.ReconnectMaximumBackoff = 8 * time.Second
	clientConfig.Timeout = time.Second
	broadcastClient, err := newTestBroadcastClient(clientConfig, b.ListenerAddr(), chainId, 0, nil, nil, feedErrChan, &sequencerAddr, t)
	Require(t, err)
	broadcastClient.Start(ctx)
	defer broadcastClient.StopAndWait()

	registered := time.NewTimer(10 * time.Second)
	defer registered.Stop()
	for b.ClientCount() < 1 {
		select {
		case <-registered.C:
			t.Fatal("Client did not connect to the feed")
		case <-time.After(5 * time.Millisecond):
		}
	}
	stopBroadcaster()

	dialsBefore := broadcastClient.GetDialCount()
	time.Sleep(3 * time.Second)
	if dials := broadcastClient.GetDialCount() - dialsBefore; dials < 1 || dials > 15 {
		t.Errorf("client dialled %d times in 3s against a down feed, want between 1 and 15", dials)
	}
}

func TestFatalErrorOnReconnectStopsReader(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	chainId := uint64(8742)
	serverErrChan := make(chan error, 10)

	goodConfig := wsbroadcastserver.DefaultTestBroadcasterConfig
	good := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &goodConfig }, chainId, serverErrChan, dataSigner)
	Require(t, good.Initialize())
	Require(t, good.Start(ctx))
	stopGood := sync.OnceFunc(good.StopAndWait)
	defer stopGood()
	proxyAddr, setUpstream, _ := startSwitchableProxy(t, good.ListenerAddr(), 0)

	clientConfig := DefaultTestConfig
	clientConfig.RequireChainId = true
	clientConfig.Timeout = 200 * time.Millisecond
	ts := newDummyTransactionStreamer(chainId, nil)
	clientErrChan := make(chan error, 10)
	broadcastClient, err := newTestBroadcastClient(clientConfig, proxyAddr, chainId, 0, ts, nil, clientErrChan, &sequencerAddr, t)
	Require(t, err)
	broadcastClient.Start(ctx)
	defer stopClientDraining(broadcastClient, ts)

	Require(t, good.BroadcastFeedMessages(feedMessage(t, good, 0)))
	connectTimer := time.NewTimer(5 * time.Second)
	defer connectTimer.Stop()
	select {
	case err := <-serverErrChan:
		t.Fatalf("Broadcaster error: %s", err.Error())
	case <-ts.messageReceiver:
	case <-connectTimer.C:
		t.Fatal("client never connected to the good broadcaster")
	}
	// A resent backlog would otherwise block the reader before the bad feed.
	go func() {
		for {
			select {
			case <-ts.messageReceiver:
			case <-ctx.Done():
				return
			}
		}
	}()

	badConfig := wsbroadcastserver.DefaultTestBroadcasterConfig
	bad := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &badConfig }, chainId, serverErrChan, dataSigner)
	Require(t, bad.Initialize())
	Require(t, bad.StartWithHeader(ctx, ws.HandshakeHeaderHTTP(http.Header{
		wsbroadcastserver.HTTPHeaderFeedServerVersion: []string{strconv.Itoa(wsbroadcastserver.FeedServerVersion)},
	})))
	defer bad.StopAndWait()

	setUpstream(bad.ListenerAddr())
	stopGood()

	fatalTimer := time.NewTimer(15 * time.Second)
	defer fatalTimer.Stop()
	select {
	case err := <-clientErrChan:
		if !errors.Is(err, ErrMissingChainId) {
			t.Fatalf("Unexpected error %v", err)
		}
	case <-fatalTimer.C:
		t.Fatal("client did not report the fatal reconnect error")
	}

	dialsAtFatal := broadcastClient.GetDialCount()
	time.Sleep(2 * time.Second)
	if extra := len(clientErrChan); extra != 0 {
		t.Errorf("fatal error reported %d more times; reader loop did not stop", extra)
	}
	if dials := broadcastClient.GetDialCount(); dials != dialsAtFatal {
		t.Errorf("dials went %d -> %d after the fatal error; reader loop did not stop", dialsAtFatal, dials)
	}
}

func TestNextReconnectBackoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		initial  time.Duration
		maximum  time.Duration
		current  time.Duration
		expected time.Duration
	}{
		{"first attempt uses initial", time.Second, 64 * time.Second, 0, time.Second},
		{"doubles", time.Second, 64 * time.Second, 8 * time.Second, 16 * time.Second},
		{"caps at maximum", time.Second, 64 * time.Second, 64 * time.Second, 64 * time.Second},
		{"clamps down when maximum lowered", time.Second, 5 * time.Second, 100 * time.Second, 5 * time.Second},
		{"non-positive config does not spin", 0, 0, 0, 500 * time.Millisecond},
		{"zero maximum pins to initial", 200 * time.Millisecond, 0, 200 * time.Millisecond, 200 * time.Millisecond},
		{"initial below the fallback is honored", 100 * time.Millisecond, 5 * time.Second, 0, 100 * time.Millisecond},
		{"initial above maximum", 10 * time.Second, 5 * time.Second, 0, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nextReconnectBackoff(tc.current, tc.initial, tc.maximum); got != tc.expected {
				t.Errorf("nextReconnectBackoff(%v) = %v, want %v", tc.current, got, tc.expected)
			}
		})
	}
}

func TestReconnectBackoff(t *testing.T) {
	t.Parallel()
	const initial, maximum = time.Second, 4 * time.Second
	firstWaits := make(map[time.Duration]bool)
	cappedWaits := make(map[time.Duration]bool)
	for range 100 {
		var b reconnectBackoff
		first := b.next(initial, maximum)
		if first >= initial {
			t.Fatalf("first next() = %v, want under %v", first, initial)
		}
		firstWaits[first] = true
		b.reset()
		for i, want := range []struct{ lo, hi time.Duration }{
			{0, initial - 1},
			{initial + 1, 2 * initial},
			{2*initial + 1, maximum},
			{maximum/2 + 1, maximum},
			{0, -1},
			{0, initial - 1},
			{initial + 1, 2 * initial},
		} {
			if want.hi < 0 {
				b.reset()
				continue
			}
			got := b.next(initial, maximum)
			if got < want.lo || got > want.hi {
				t.Fatalf("step %d: next() = %v, want in [%v, %v]", i, got, want.lo, want.hi)
			}
			if i == 3 {
				cappedWaits[got] = true
			}
		}
	}
	if len(firstWaits) < 2 {
		t.Error("first wait never varied, so clients dropped together would redial together")
	}
	if len(cappedWaits) < 2 {
		t.Error("wait at the maximum never varied, so clients failing together would retry together")
	}
}

func TestReconnectBackoffFailureLogLevel(t *testing.T) {
	t.Parallel()
	const initial, maximum = time.Second, 4 * time.Second
	var b reconnectBackoff
	wantLevel := func(step string, want func(string, ...interface{})) {
		t.Helper()
		if !util.CompareLogLevels(b.failureLogLevel(), want) {
			t.Errorf("%s: failureLogLevel() returned the wrong level", step)
		}
	}
	wantLevel("before any failure", log.Warn)
	if got := b.failingFor(); got != 0 {
		t.Errorf("failingFor() before any failure = %v, want 0", got)
	}
	b.next(initial, maximum)
	wantLevel("just started failing", log.Warn)
	b.failingSince = time.Now().Add(-reconnectErrorThreshold)
	if got := b.failingFor(); got < reconnectErrorThreshold {
		t.Errorf("failingFor() = %v, want at least %v", got, reconnectErrorThreshold)
	}
	b.next(initial, maximum)
	wantLevel("failing past the threshold", log.Error)
	b.reset()
	wantLevel("after a healthy connection", log.Warn)
	b.next(initial, maximum)
	wantLevel("failing again after a healthy connection", log.Warn)
}

func TestReconnectBackoffJumpToMaximum(t *testing.T) {
	t.Parallel()
	earlier := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name             string
		initial, maximum time.Duration
		start            reconnectBackoff
		capped           time.Duration
	}{
		{"before any wait", time.Second, 4 * time.Second, reconnectBackoff{}, 4 * time.Second},
		{"partway up", time.Second, 4 * time.Second, reconnectBackoff{current: 2 * time.Second, failingSince: earlier}, 4 * time.Second},
		{"maximum below initial", time.Second, 0, reconnectBackoff{}, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.start
			b.jumpToMaximum(tc.initial, tc.maximum)
			if got := b.next(tc.initial, tc.maximum); got <= tc.capped/2 || got > tc.capped {
				t.Errorf("next() after jumpToMaximum = %v, want in (%v, %v]", got, tc.capped/2, tc.capped)
			}
			if b.failingSince.IsZero() {
				t.Error("failingSince unset after the wait, so failures would never escalate to Error")
			}
			if !tc.start.failingSince.IsZero() && !b.failingSince.Equal(tc.start.failingSince) {
				t.Errorf("failingSince moved from %v to %v", tc.start.failingSince, b.failingSince)
			}
		})
	}
}

func TestReconnectBackoffWaitStopsOnCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var b reconnectBackoff
	start := time.Now()
	if err := b.wait(ctx, time.Hour, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("wait() err = %v, want %v", err, context.Canceled)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("wait() took %v after cancel", elapsed)
	}
}

func TestShortLivedConnectionsBackOff(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	config.Ping = 50 * time.Millisecond
	config.ClientTimeout = 150 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	feedErrChan := make(chan error, 10)
	chainId := uint64(8742)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &config }, chainId, feedErrChan, dataSigner)
	Require(t, b.Initialize())
	Require(t, b.Start(ctx))
	defer b.StopAndWait()
	proxyAddr, _, _ := startSwitchableProxy(t, b.ListenerAddr(), 300*time.Millisecond)

	clientConfig := DefaultTestConfig
	clientConfig.ReconnectInitialBackoff = 200 * time.Millisecond
	clientConfig.ReconnectMaximumBackoff = 8 * time.Second
	clientConfig.Timeout = time.Second
	broadcastClient, err := newTestBroadcastClient(clientConfig, proxyAddr, chainId, 0, nil, nil, feedErrChan, &sequencerAddr, t)
	Require(t, err)
	broadcastClient.Start(ctx)
	defer broadcastClient.StopAndWait()

	// Pings arrive on every connection, so resetting on any read would redial about 10 times.
	time.Sleep(3 * time.Second)
	select {
	case err := <-feedErrChan:
		t.Fatalf("Broadcaster error: %s", err.Error())
	default:
	}
	if redials := broadcastClient.GetDialCount() - 1; redials < 1 || redials > 6 {
		t.Errorf("client redialled %d times in 3s against a server dropping connections after 300ms, want between 1 and 6", redials)
	}
}

func TestHealthyConnectionResetsBackoff(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	config.Ping = 50 * time.Millisecond
	config.ClientTimeout = 150 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	feedErrChan := make(chan error, 10)
	chainId := uint64(8742)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &config }, chainId, feedErrChan, dataSigner)
	Require(t, b.Initialize())
	Require(t, b.Start(ctx))
	defer b.StopAndWait()
	proxyAddr, _, dropConns := startSwitchableProxy(t, b.ListenerAddr(), 0)

	clientConfig := DefaultTestConfig
	clientConfig.ReconnectInitialBackoff = 200 * time.Millisecond
	clientConfig.ReconnectMaximumBackoff = 8 * time.Second
	clientConfig.Timeout = time.Second
	broadcastClient, err := newTestBroadcastClient(clientConfig, proxyAddr, chainId, 0, nil, nil, feedErrChan, &sequencerAddr, t)
	Require(t, err)
	broadcastClient.Start(ctx)
	defer broadcastClient.StopAndWait()

	waitForDials := func(want int64, within time.Duration) time.Duration {
		t.Helper()
		start := time.Now()
		for broadcastClient.GetDialCount() < want {
			if time.Since(start) > within {
				t.Fatalf("client made %d dials, want %d within %v", broadcastClient.GetDialCount(), want, within)
			}
			time.Sleep(5 * time.Millisecond)
		}
		return time.Since(start)
	}

	dropWhenConnected := func() {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for dropConns() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("client did not reconnect through the proxy")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// Short-lived connections grow the backoff to at least 1.6s, so the next redial is quick only if a healthy connection resets it.
	for range 4 {
		dials := broadcastClient.GetDialCount()
		dropWhenConnected()
		waitForDials(dials+1, 5*time.Second)
	}
	time.Sleep(minimumHealthyConnection + 3*time.Second)
	dials := broadcastClient.GetDialCount()
	dropWhenConnected()
	if elapsed := waitForDials(dials+1, 10*time.Second); elapsed > time.Second {
		t.Errorf("redial took %v after a connection that stayed up %v, want under 1s", elapsed, minimumHealthyConnection)
	}
	select {
	case err := <-feedErrChan:
		t.Fatalf("Broadcaster error: %s", err.Error())
	default:
	}
}

func TestConnectWithBackoffOnRejectedHandshake(t *testing.T) {
	for _, tc := range []struct {
		name               string
		status             int
		start              reconnectBackoff
		minDials, maxDials int64
		rateLimited        bool
	}{
		{name: "rate limited jumps to the maximum", status: http.StatusTooManyRequests, minDials: 1, maxDials: 1, rateLimited: true},
		{name: "other rejections back off from the initial wait", status: http.StatusServiceUnavailable, minDials: 3, maxDials: math.MaxInt64},
		{name: "continues the reader's backoff", status: http.StatusServiceUnavailable, start: reconnectBackoff{current: 4 * time.Second}, minDials: 1, maxDials: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logHandler := testhelpers.InitTestLog(t, slog.LevelDebug)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer server.Close()

			clientConfig := DefaultTestConfig
			clientConfig.ReconnectInitialBackoff = 100 * time.Millisecond
			clientConfig.ReconnectMaximumBackoff = 8 * time.Second
			broadcastClient, err := newTestBroadcastClient(clientConfig, server.Listener.Addr(), 0, 0, nil, nil, make(chan error, 10), nil, t)
			Require(t, err)

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			backoff := tc.start
			if _, err := broadcastClient.connectWithBackoff(ctx, &backoff); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("connectWithBackoff() err = %v, want %v", err, context.DeadlineExceeded)
			}
			if dials := broadcastClient.GetDialCount(); dials < tc.minDials || dials > tc.maxDials {
				t.Errorf("dialled %d times in 1s, want between %d and %d", dials, tc.minDials, tc.maxDials)
			}
			if logged := logHandler.WasLoggedAtLevel("rate limit exceeded", slog.LevelError); logged != tc.rateLimited {
				t.Errorf("rate limit logged at Error = %v, want %v", logged, tc.rateLimited)
			}
		})
	}
}

func TestStopAndWaitDoesNotWaitForReadTimeout(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := wsbroadcastserver.DefaultTestBroadcasterConfig
	config.Ping = 50 * time.Second
	config.ClientTimeout = 150 * time.Second

	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	feedErrChan := make(chan error, 10)
	chainId := uint64(8742)
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &config }, chainId, feedErrChan, dataSigner)
	Require(t, b.Initialize())
	Require(t, b.Start(ctx))
	defer b.StopAndWait()

	clientConfig := DefaultTestConfig
	clientConfig.Timeout = 30 * time.Second
	broadcastClient, err := newTestBroadcastClient(clientConfig, b.ListenerAddr(), chainId, 0, nil, nil, feedErrChan, &sequencerAddr, t)
	Require(t, err)
	broadcastClient.Start(ctx)

	awaitClientCount(t, b, 1, 10*time.Second)
	start := time.Now()
	broadcastClient.StopAndWait()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("StopAndWait took %v on a quiet feed, want it not to wait for the %v read timeout", elapsed, clientConfig.Timeout)
	}
}
