// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package broadcastclient

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/broadcaster"
	"github.com/offchainlabs/nitro/broadcaster/message"
	"github.com/offchainlabs/nitro/util/httperror"
	"github.com/offchainlabs/nitro/util/signature"
	"github.com/offchainlabs/nitro/wsbroadcastserver"
)

func TestRestConfigValidate(t *testing.T) {
	t.Parallel()
	enabled := func(url string, timeout time.Duration) *RestConfig {
		return &RestConfig{Enable: true, URL: url, Timeout: timeout}
	}
	if err := enabled("http://archive.example", 0).Validate(); err == nil {
		t.Error("a non-positive timeout should be rejected when backfill is enabled")
	}
	// The point of requiring the url: backfill cannot be on without somewhere to read from.
	if err := enabled("", time.Second).Validate(); err == nil {
		t.Error("an empty url should be rejected when backfill is enabled")
	}
	if err := enabled("ws://archive.example", time.Second).Validate(); err == nil {
		t.Error("a websocket url should be rejected")
	}
	Require(t, enabled("http://archive.example", time.Second).Validate())
	// A config built as a literal leaves these zero, which must stay valid while backfill is off.
	if err := (&RestConfig{}).Validate(); err != nil {
		t.Errorf("the zero value should be valid: %v", err)
	}
}

// mockArchive serves the feed's REST backlog API the way arb-relay does, so the client is tested
// against the real contract: gzipped bodies, gzip required, and cacheable 404s that never say
// whether a chunk is unsettled or evicted.
type mockArchive struct {
	server *httptest.Server
	// chunks[start] holds the messages of a published chunk.
	chunks    map[uint64][]*message.BroadcastFeedMessage
	chainId   uint64
	chunkSize uint64
	// firstPublished is the lowest chunk this archive still holds.
	firstPublished uint64

	mu sync.Mutex
	// Set to serve a body verbatim instead of the real chunk, for malformed-input cases.
	badChunkBody []byte
	badInfoBody  []byte
	// chunkRequests counts well-formed chunk requests, whatever the answer.
	chunkRequests int
}

func newMockArchive(t *testing.T, chainId, chunkSize uint64) *mockArchive {
	t.Helper()
	a := &mockArchive{
		chunks:    make(map[uint64][]*message.BroadcastFeedMessage),
		chainId:   chainId,
		chunkSize: chunkSize,
	}
	a.server = httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(a.server.Close)
	return a
}

func (a *mockArchive) url() string { return a.server.URL }

// publish stores the messages as chunks, which is what the archive will serve.
func (a *mockArchive) publish(messages []*message.BroadcastFeedMessage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for start := uint64(0); start+a.chunkSize <= uint64(len(messages)); start += a.chunkSize {
		a.chunks[start] = messages[start : start+a.chunkSize]
	}
}

// evictBelow drops the chunks before start, as the archive does once they finalize.
func (a *mockArchive) evictBelow(start uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for published := range a.chunks {
		if published < start {
			delete(a.chunks, published)
		}
	}
	a.firstPublished = start
}

func (a *mockArchive) chunkRequestCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.chunkRequests
}

func (a *mockArchive) setChainId(chainId uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.chainId = chainId
}

func (a *mockArchive) setBadInfoBody(body []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.badInfoBody = body
}

func (a *mockArchive) setBadChunkBody(body []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.badChunkBody = body
}

func (a *mockArchive) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	chainId, badInfoBody, badChunkBody := a.chainId, a.badInfoBody, a.badChunkBody
	a.mu.Unlock()

	if r.URL.Path == feedInfoPath {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		if badInfoBody != nil {
			_, _ = w.Write(badInfoBody)
			return
		}
		_ = json.NewEncoder(w).Encode(feedInfo{
			ChainId:     chainId,
			FeedVersion: message.V1,
			ChunkSize:   a.chunkSize,
		})
		return
	}

	rawStart, ok := strings.CutPrefix(r.URL.Path, feedChunkPathPrefix)
	if !ok {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNotFound)
		return
	}
	start, err := strconv.ParseUint(rawStart, 10, 64)
	if err != nil || strconv.FormatUint(start, 10) != rawStart || start%a.chunkSize != 0 {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	a.chunkRequests++
	a.mu.Unlock()
	if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNotAcceptable)
		return
	}
	a.mu.Lock()
	messages, published := a.chunks[start]
	firstPublished := a.firstPublished
	a.mu.Unlock()
	if !published {
		// Both classes are cacheable 404s; only the max-age differs, which is why the client
		// must not read it.
		if start < firstPublished {
			w.Header().Set("Cache-Control", "public, max-age=2")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=1")
		}
		w.WriteHeader(http.StatusNotFound)
		return
	}

	var body []byte
	if badChunkBody != nil {
		body = badChunkBody
	} else {
		body, err = json.Marshal(message.BroadcastMessage{Version: message.V1, Messages: messages})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("Cache-Control", "public, max-age=600, immutable")
	gz := gzip.NewWriter(w)
	defer gz.Close()
	_, _ = gz.Write(body)
}

// backfillStreamer is a stand-in for the transaction streamer: it accepts contiguous messages and
// reports a head that advances as they land.
type backfillStreamer struct {
	mu       sync.Mutex
	messages []*message.BroadcastFeedMessage
	head     arbutil.MessageIndex
	// refuse makes every backfill write a silent no-op; failWith makes it fail with that error.
	refuse   bool
	failWith error
}

func (s *backfillStreamer) GetMessageCount() (arbutil.MessageIndex, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.head, nil
}

func (s *backfillStreamer) AddBroadcastBackfillMessages(feedMessages []*message.BroadcastFeedMessage) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failWith != nil {
		return 0, s.failWith
	}
	if s.refuse {
		return 0, nil
	}
	var written int
	for _, msg := range feedMessages {
		if msg.SequenceNumber < s.head {
			continue // already stored, as the real streamer trims duplicates
		}
		if msg.SequenceNumber != s.head {
			return written, fmt.Errorf("message %v is not contiguous with head %v", msg.SequenceNumber, s.head)
		}
		s.messages = append(s.messages, msg)
		s.head++
		written++
	}
	return written, nil
}

func (s *backfillStreamer) getMessages() []*message.BroadcastFeedMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*message.BroadcastFeedMessage{}, s.messages...)
}

func (s *backfillStreamer) accept() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuse = false
}

func (s *backfillStreamer) setHead(head arbutil.MessageIndex) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.head = head
}

// signedMessages builds count feed messages signed the way the sequencer signs them.
func signedMessages(t *testing.T, chainId uint64, count int) ([]*message.BroadcastFeedMessage, *signature.VerifierConfig) {
	t.Helper()
	privateKey, err := crypto.GenerateKey()
	Require(t, err)
	sequencerAddr := crypto.PubkeyToAddress(privateKey.PublicKey)
	dataSigner := signature.DataSignerFromPrivateKey(privateKey)

	broadcasterConfig := wsbroadcastserver.DefaultTestBroadcasterConfig
	b := broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &broadcasterConfig }, chainId, make(chan error, 10), dataSigner)

	messages := make([]*message.BroadcastFeedMessage, 0, count)
	for i := 0; i < count; i++ {
		msg, err := b.NewBroadcastFeedMessage(arbostypes.MessageWithMetadataAndBlockInfo{
			MessageWithMeta: arbostypes.EmptyTestMessageWithMetadata,
			BlockHash:       nil,
			BlockMetadata:   nil,
		}, arbutil.MessageIndex(i)) // #nosec G115
		Require(t, err)
		messages = append(messages, msg)
	}

	// Testing config rather than the default: the default accepts any signature when there is no
	// address verifier to consult, which would defeat the point of checking them here.
	verifierConfig := signature.TestingFeedVerifierConfig
	verifierConfig.AllowedAddresses = []string{sequencerAddr.Hex()}
	return messages, &verifierConfig
}

func newTestBackfiller(t *testing.T, chainId uint64, archiveURL string, verify *signature.VerifierConfig, streamer BackfillTransactionStreamerInterface, target func() arbutil.MessageIndex) *Backfiller {
	t.Helper()
	config := DefaultTestConfig
	config.Verify = *verify
	config.Rest.Enable = true
	config.Rest.URL = archiveURL
	backfiller, err := NewBackfiller(func() *Config { return &config }, chainId, streamer, nil, target)
	Require(t, err)
	return backfiller
}

// runOnce runs a single pass outside the poll loop and checks what it reported and how many chunk
// requests it cost, so a run that should end is proven to end rather than assumed from a sleep.
func runOnce(t *testing.T, ctx context.Context, backfiller *Backfiller, archive *mockArchive, wantFilled, wantProgressed bool, wantChunkRequests int) {
	t.Helper()
	filled, progressed := backfiller.runBackfill(ctx)
	if filled != wantFilled || progressed != wantProgressed {
		t.Fatalf("run reported filled=%v progressed=%v, expected filled=%v progressed=%v", filled, progressed, wantFilled, wantProgressed)
	}
	if got := archive.chunkRequestCount(); got != wantChunkRequests {
		t.Fatalf("archive served %v chunk requests, expected %v", got, wantChunkRequests)
	}
}

func TestBackfillerFillsGap(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const chainId = uint64(9742)
	messages, verify := signedMessages(t, chainId, 20)
	archive := newMockArchive(t, chainId, 5)
	archive.publish(messages)

	streamer := &backfillStreamer{}
	// The feed head sits at the last message, so everything below it is a gap.
	backfiller := newTestBackfiller(t, chainId, archive.url(), verify, streamer, func() arbutil.MessageIndex {
		return arbutil.MessageIndex(len(messages) - 1)
	})
	backfiller.Start(ctx)
	defer backfiller.StopAndWait()
	backfiller.Trigger()

	awaitHead(t, streamer, arbutil.MessageIndex(len(messages)), 5*time.Second)
	for i, msg := range streamer.getMessages() {
		if uint64(msg.SequenceNumber) != uint64(i) { // #nosec G115
			t.Fatalf("message %v has sequence number %v", i, msg.SequenceNumber)
		}
	}
}

func TestBackfillerStopsOnMissingChunk(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const chainId = uint64(9742)
	messages, verify := signedMessages(t, chainId, 20)
	archive := newMockArchive(t, chainId, 5)
	// Only the first two chunks are published; the rest is past the archive's frontier.
	archive.publish(messages[:10])

	streamer := &backfillStreamer{}
	backfiller := newTestBackfiller(t, chainId, archive.url(), verify, streamer, func() arbutil.MessageIndex {
		return arbutil.MessageIndex(len(messages) - 1)
	})

	// Two chunks land, the third is a 404, and the run ends there having made progress.
	runOnce(t, ctx, backfiller, archive, false, true, 3)
	if head, _ := streamer.GetMessageCount(); head != 10 {
		t.Fatalf("head is %v, expected the run to stop at the archive's frontier", head)
	}

	// Once the archive publishes more, the pending run picks it up without a fresh trigger.
	backfiller.Start(ctx)
	defer backfiller.StopAndWait()
	backfiller.Trigger()
	archive.publish(messages)
	awaitHead(t, streamer, arbutil.MessageIndex(len(messages)), 10*time.Second)
}

func TestBackfillerEvictedChunkEndsRun(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const chainId = uint64(9742)
	messages, verify := signedMessages(t, chainId, 20)
	archive := newMockArchive(t, chainId, 5)
	archive.publish(messages)
	// The node is behind what the archive still holds.
	archive.evictBelow(10)

	streamer := &backfillStreamer{}
	backfiller := newTestBackfiller(t, chainId, archive.url(), verify, streamer, func() arbutil.MessageIndex {
		return arbutil.MessageIndex(len(messages) - 1)
	})

	// The first chunk the node needs is gone, so the run ends after one request with nothing applied.
	runOnce(t, ctx, backfiller, archive, false, false, 1)
	if head, _ := streamer.GetMessageCount(); head != 0 {
		t.Fatalf("head is %v, expected no messages from an evicted range", head)
	}

	// When the node catches up into the retained window, backfill resumes.
	streamer.setHead(10)
	backfiller.Start(ctx)
	defer backfiller.StopAndWait()
	backfiller.Trigger()
	awaitHead(t, streamer, arbutil.MessageIndex(len(messages)), 10*time.Second)
}

func TestBackfillerRejectsBadArchive(t *testing.T) {
	t.Parallel()
	const chainId = uint64(9742)
	messages, verify := signedMessages(t, chainId, 10)

	for _, tc := range []struct {
		name  string
		setup func(a *mockArchive)
	}{
		{
			name:  "wrong chain id",
			setup: func(a *mockArchive) { a.setChainId(chainId + 1) },
		},
		{
			name: "wrong feed version",
			setup: func(a *mockArchive) {
				a.setBadInfoBody([]byte(fmt.Sprintf(`{"chainId":%d,"feedVersion":2,"chunkSize":5}`, chainId)))
			},
		},
		{
			name: "zero chunk size",
			setup: func(a *mockArchive) {
				a.setBadInfoBody([]byte(fmt.Sprintf(`{"chainId":%d,"feedVersion":1,"chunkSize":0}`, chainId)))
			},
		},
		{
			name: "absurd chunk size",
			setup: func(a *mockArchive) {
				a.setBadInfoBody([]byte(fmt.Sprintf(`{"chainId":%d,"feedVersion":1,"chunkSize":100000000}`, chainId)))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			archive := newMockArchive(t, chainId, 5)
			archive.publish(messages)
			tc.setup(archive)

			streamer := &backfillStreamer{}
			backfiller := newTestBackfiller(t, chainId, archive.url(), verify, streamer, func() arbutil.MessageIndex {
				return arbutil.MessageIndex(len(messages) - 1)
			})

			// The info check fails, so the run ends before asking for any chunk.
			runOnce(t, ctx, backfiller, archive, false, false, 0)
			if head, _ := streamer.GetMessageCount(); head != 0 {
				t.Fatalf("head is %v, expected nothing to be applied from an unusable archive", head)
			}
		})
	}
}

// TestBackfillerJoinsBasePath pins that request paths are joined onto the configured base rather
// than concatenated: a trailing slash or a path prefix must not produce a double slash, which the
// archive would answer with a permanent 404.
func TestBackfillerJoinsBasePath(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const chainId = uint64(9742)
	messages, verify := signedMessages(t, chainId, 10)
	archive := newMockArchive(t, chainId, 5)
	archive.publish(messages)

	backfiller := newTestBackfiller(t, chainId, archive.url()+"/", verify, &backfillStreamer{}, func() arbutil.MessageIndex {
		return arbutil.MessageIndex(len(messages) - 1)
	})
	_, err := backfiller.fetchInfo(ctx)
	Require(t, err)
}

// TestBackfillerReportsInfoNotFound pins that a 404 on the info path is reported as the status it
// is, not as a missing chunk: a wrong url prefix has to read as a wrong url.
func TestBackfillerReportsInfoNotFound(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const chainId = uint64(9742)
	messages, verify := signedMessages(t, chainId, 10)
	archive := newMockArchive(t, chainId, 5)
	archive.publish(messages)

	backfiller := newTestBackfiller(t, chainId, archive.url()+"/relay", verify, &backfillStreamer{}, func() arbutil.MessageIndex {
		return arbutil.MessageIndex(len(messages) - 1)
	})
	_, err := backfiller.fetchInfo(ctx)
	if err == nil {
		t.Fatal("expected the misplaced info path to fail")
	}
	if errors.Is(err, errChunkMissing) {
		t.Fatalf("info 404 was reported as a missing chunk: %v", err)
	}
	var status *httperror.HTTPError
	if !errors.As(err, &status) || status.StatusCode != http.StatusNotFound {
		t.Fatalf("expected a 404 status error, got %v", err)
	}
}

// TestBackfillerClassifiesContractErrors pins which failures count as permanent: the info checks
// and a refused gzip contract, but not a transient read failure or a plain server error.
func TestBackfillerClassifiesContractErrors(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const chainId = uint64(9742)
	messages, verify := signedMessages(t, chainId, 10)

	fetchInfoErr := func(t *testing.T, setup func(a *mockArchive)) error {
		t.Helper()
		archive := newMockArchive(t, chainId, 5)
		archive.publish(messages)
		setup(archive)
		backfiller := newTestBackfiller(t, chainId, archive.url(), verify, &backfillStreamer{}, func() arbutil.MessageIndex {
			return arbutil.MessageIndex(len(messages) - 1)
		})
		_, err := backfiller.fetchInfo(ctx)
		if err == nil {
			t.Fatal("expected the info fetch to fail")
		}
		return err
	}

	for _, tc := range []struct {
		name     string
		err      error
		contract bool
	}{
		{
			name:     "wrong chain id",
			err:      fetchInfoErr(t, func(a *mockArchive) { a.setChainId(chainId + 1) }),
			contract: true,
		},
		{
			name: "wrong feed version",
			err: fetchInfoErr(t, func(a *mockArchive) {
				a.setBadInfoBody([]byte(fmt.Sprintf(`{"chainId":%d,"feedVersion":2,"chunkSize":5}`, chainId)))
			}),
			contract: true,
		},
		{
			name: "zero chunk size",
			err: fetchInfoErr(t, func(a *mockArchive) {
				a.setBadInfoBody([]byte(fmt.Sprintf(`{"chainId":%d,"feedVersion":1,"chunkSize":0}`, chainId)))
			}),
			contract: true,
		},
		{
			name:     "unparsable info body",
			err:      fetchInfoErr(t, func(a *mockArchive) { a.setBadInfoBody([]byte("not json")) }),
			contract: false,
		},
		{name: "gzip refused", err: &httperror.HTTPError{StatusCode: http.StatusNotAcceptable}, contract: true},
		{name: "server error", err: &httperror.HTTPError{StatusCode: http.StatusBadGateway}, contract: false},
		{name: "misaligned start", err: &httperror.HTTPError{StatusCode: http.StatusBadRequest}, contract: false},
		{name: "missing chunk", err: errChunkMissing, contract: false},
	} {
		if got := isContractError(tc.err); got != tc.contract {
			t.Errorf("%v: isContractError = %v, expected %v (err: %v)", tc.name, got, tc.contract, tc.err)
		}
	}
}

// TestHTTPStatusRetryable pins the retry rule: only the archive's own final answers skip the budget.
func TestHTTPStatusRetryable(t *testing.T) {
	t.Parallel()
	for code, retryable := range map[int]bool{
		http.StatusNotFound:            false,
		http.StatusBadRequest:          false,
		http.StatusNotAcceptable:       false,
		http.StatusForbidden:           true,
		http.StatusRequestTimeout:      true,
		http.StatusTooManyRequests:     true,
		http.StatusInternalServerError: true,
		http.StatusBadGateway:          true,
	} {
		if got := retryableStatus(&httperror.HTTPError{StatusCode: code}); got != retryable {
			t.Errorf("status %v: retryable = %v, expected %v", code, got, retryable)
		}
	}
}

func TestBackfillerRejectsBadChunk(t *testing.T) {
	t.Parallel()
	const chainId = uint64(9742)
	messages, verify := signedMessages(t, chainId, 10)
	otherMessages, _ := signedMessages(t, chainId, 10)

	marshal := func(t *testing.T, msg message.BroadcastMessage) []byte {
		t.Helper()
		body, err := json.Marshal(msg)
		Require(t, err)
		return body
	}

	for _, tc := range []struct {
		name string
		body func(t *testing.T) []byte
	}{
		{
			name: "wrong version",
			body: func(t *testing.T) []byte {
				return marshal(t, message.BroadcastMessage{Version: 2, Messages: messages[:5]})
			},
		},
		{
			name: "short chunk",
			body: func(t *testing.T) []byte {
				return marshal(t, message.BroadcastMessage{Version: message.V1, Messages: messages[:3]})
			},
		},
		{
			name: "non-contiguous sequence numbers",
			body: func(t *testing.T) []byte {
				return marshal(t, message.BroadcastMessage{Version: message.V1, Messages: messages[1:6]})
			},
		},
		{
			name: "signed by someone else",
			body: func(t *testing.T) []byte {
				return marshal(t, message.BroadcastMessage{Version: message.V1, Messages: otherMessages[:5]})
			},
		},
		{
			name: "nil message",
			body: func(t *testing.T) []byte {
				return []byte(`{"version":1,"messages":[null,null,null,null,null]}`)
			},
		},
		{
			name: "nil inner message",
			body: func(t *testing.T) []byte {
				one := `{"sequenceNumber":%d,"message":{"message":null,"delayedMessagesRead":0},"signatureV2":null}`
				parts := make([]string, 5)
				for i := range parts {
					parts[i] = fmt.Sprintf(one, i)
				}
				return []byte(`{"version":1,"messages":[` + strings.Join(parts, ",") + `]}`)
			},
		},
		{
			name: "nil header",
			body: func(t *testing.T) []byte {
				one := `{"sequenceNumber":%d,"message":{"message":{"header":null,"l2Msg":""},"delayedMessagesRead":0},"signatureV2":null}`
				parts := make([]string, 5)
				for i := range parts {
					parts[i] = fmt.Sprintf(one, i)
				}
				return []byte(`{"version":1,"messages":[` + strings.Join(parts, ",") + `]}`)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			archive := newMockArchive(t, chainId, 5)
			archive.publish(messages)
			archive.setBadChunkBody(tc.body(t))

			streamer := &backfillStreamer{}
			backfiller := newTestBackfiller(t, chainId, archive.url(), verify, streamer, func() arbutil.MessageIndex {
				return arbutil.MessageIndex(len(messages) - 1)
			})

			// A malformed chunk ends the run after one request, is not applied, and must not panic.
			runOnce(t, ctx, backfiller, archive, false, false, 1)
			if head, _ := streamer.GetMessageCount(); head != 0 {
				t.Fatalf("head is %v, expected a malformed chunk to be rejected", head)
			}
		})
	}
}

// TestBackfillerGivesUpWhenNothingLands covers the no-progress guard: if the streamer keeps
// accepting chunks without the head moving, the run has to stop rather than fetch the same chunk
// forever. The run is called directly so the chunk count is exact and no timer is involved.
func TestBackfillerGivesUpWhenNothingLands(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const chainId = uint64(9742)
	messages, verify := signedMessages(t, chainId, 20)
	archive := newMockArchive(t, chainId, 5)
	archive.publish(messages)

	streamer := &backfillStreamer{refuse: true}
	backfiller := newTestBackfiller(t, chainId, archive.url(), verify, streamer, func() arbutil.MessageIndex {
		return arbutil.MessageIndex(len(messages) - 1)
	})

	runOnce(t, ctx, backfiller, archive, false, false, backfillMaxNoProgress)
	if head, _ := streamer.GetMessageCount(); head != 0 {
		t.Fatalf("head is %v, expected the refusing streamer to store nothing", head)
	}

	// Once the streamer accepts, the next run starts over from the head and fills the gap.
	streamer.accept()
	backfiller.Start(ctx)
	defer backfiller.StopAndWait()
	backfiller.Trigger()
	awaitHead(t, streamer, arbutil.MessageIndex(len(messages)), 10*time.Second)
}

// TestBackfillerEndsRunOnStreamerVerdict pins that a typed refusal from the streamer ends the run
// after a single fetch, and that a node which will not sync further treats the gap as closed.
func TestBackfillerEndsRunOnStreamerVerdict(t *testing.T) {
	t.Parallel()
	const chainId = uint64(9742)
	messages, verify := signedMessages(t, chainId, 10)

	for _, tc := range []struct {
		name       string
		err        error
		wantFilled bool
	}{
		{name: "sync target reached", err: TransactionStreamerBlockCreationStopped, wantFilled: true},
		{name: "archive diverged", err: ErrBackfillDiverged},
		{name: "feed reorg pending", err: ErrBackfillFeedReorgPending},
		{name: "other error", err: errors.New("database closed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			archive := newMockArchive(t, chainId, 5)
			archive.publish(messages)
			streamer := &backfillStreamer{failWith: tc.err}
			backfiller := newTestBackfiller(t, chainId, archive.url(), verify, streamer, func() arbutil.MessageIndex {
				return arbutil.MessageIndex(len(messages) - 1)
			})
			runOnce(t, ctx, backfiller, archive, tc.wantFilled, false, 1)
		})
	}
}

func TestBackfillerRequiresGzip(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const chainId = uint64(9742)
	messages, verify := signedMessages(t, chainId, 10)
	archive := newMockArchive(t, chainId, 5)
	archive.publish(messages)

	streamer := &backfillStreamer{}
	backfiller := newTestBackfiller(t, chainId, archive.url(), verify, streamer, func() arbutil.MessageIndex {
		return arbutil.MessageIndex(len(messages) - 1)
	})
	backfiller.Start(ctx)
	defer backfiller.StopAndWait()
	backfiller.Trigger()

	// The archive answers 406 unless the request accepts gzip, so getting anything at all proves
	// the client left Accept-Encoding to the transport.
	awaitHead(t, streamer, arbutil.MessageIndex(len(messages)), 5*time.Second)
}

// TestNewBackfillerRequiresURL pins the config contract: backfill is opt-in, and opting in without
// an archive to read from is a configuration error rather than a silently disabled feature.
func TestNewBackfillerRequiresURL(t *testing.T) {
	t.Parallel()
	config := DefaultTestConfig
	config.Rest.Enable = true
	if _, err := NewBackfiller(func() *Config { return &config }, 9742, &backfillStreamer{}, nil, func() arbutil.MessageIndex { return 0 }); err == nil {
		t.Error("expected an error when no archive url is configured")
	}
}

func TestBackfillCapabilityHeader(t *testing.T) {
	t.Parallel()
	for _, advertise := range []bool{true, false} {
		t.Run(fmt.Sprintf("advertise=%v", advertise), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			headers := make(chan http.Header, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case headers <- r.Header.Clone():
				default:
				}
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()

			config := DefaultTestConfig
			client, err := NewBroadcastClient(
				func() *Config { return &config },
				strings.Replace(server.URL, "http://", "ws://", 1),
				9742, 0, &accumulatingTransactionStreamer{}, nil, make(chan error, 10), nil,
				func(_ int32) {},
				advertise,
			)
			Require(t, err)
			client.Start(ctx)
			defer client.StopAndWait()

			select {
			case header := <-headers:
				value := header.Get(wsbroadcastserver.HTTPHeaderFeedBackfill)
				if advertise && value != feedBackfillHeaderValue {
					t.Errorf("backfill header is %q, expected %q", value, feedBackfillHeaderValue)
				}
				if !advertise && value != "" {
					t.Errorf("backfill header is %q, expected it to be absent", value)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the handshake")
			}
		})
	}
}

func awaitHead(t *testing.T, streamer *backfillStreamer, head arbutil.MessageIndex, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		current, err := streamer.GetMessageCount()
		Require(t, err)
		if current >= head {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for head %v, got %v", head, current)
		case <-time.After(10 * time.Millisecond):
		}
	}
}
