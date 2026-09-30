// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package staker

import (
	"context"
	"errors"
	"encoding/binary"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/arbnode/mel"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/daprovider"
)

// A consistent pair of accumulator chains, built the way the Bridge builds them, so the helper's
// own reconstruction has something real to be checked against.
type inboxFixture struct {
	batches     map[uint64][]byte
	delayedMsgs map[uint64][]byte
	batchAccs   map[uint64]common.Hash
	delayedAccs map[uint64]common.Hash
}

// Every field distinct, so a packing that swaps or drops one cannot still hash correctly.
func testDelayedMessage(seqNum uint64) *arbostypes.L1IncomingMessage {
	requestId := common.BigToHash(new(big.Int).SetUint64(seqNum))
	return &arbostypes.L1IncomingMessage{
		Header: &arbostypes.L1IncomingMessageHeader{
			Kind:        arbostypes.L1MessageType_L2Message,
			Poster:      common.HexToAddress("0x1111111111111111111111111111111111111111"),
			BlockNumber: 0x2222 + seqNum,
			Timestamp:   0x3333 + seqNum,
			RequestId:   &requestId,
			L1BaseFee:   big.NewInt(0x4444),
		},
		L2msg: []byte{byte(seqNum), 0xde, 0xad, 0xbe, 0xef},
	}
}

// buildInboxFixture builds numDelayed delayed messages and one batch per entry of afterDelayedCounts.
func buildInboxFixture(t *testing.T, afterDelayedCounts []uint64, numDelayed uint64) *inboxFixture {
	t.Helper()
	f := &inboxFixture{
		batches:     make(map[uint64][]byte),
		delayedMsgs: make(map[uint64][]byte),
		batchAccs:   make(map[uint64]common.Hash),
		delayedAccs: make(map[uint64]common.Hash),
	}
	// Accumulated through AfterInboxAcc, so the fixture is not the helper's own arithmetic.
	var prevDelayedAcc common.Hash
	for i := range numDelayed {
		msg := testDelayedMessage(i)
		serialized, err := msg.Serialize()
		if err != nil {
			t.Fatalf("serializing delayed message %d: %v", i, err)
		}
		f.delayedMsgs[i] = serialized
		delayed := &mel.DelayedInboxMessage{BeforeInboxAcc: prevDelayedAcc, Message: msg}
		prevDelayedAcc = delayed.AfterInboxAcc()
		f.delayedAccs[i] = prevDelayedAcc
	}
	// Batch chain: acc = keccak(beforeAcc || dataHash || delayedAcc), per AbsBridge.
	var prevBatchAcc common.Hash
	var batchNum uint64
	for _, afterDelayedCount := range afterDelayedCounts {
		if afterDelayedCount > numDelayed {
			t.Fatalf("batch %d reads %d delayed messages, fixture has %d", batchNum, afterDelayedCount, numDelayed)
		}
		header := make([]byte, 40)
		binary.BigEndian.PutUint64(header[0:8], 100+batchNum)  // minTimestamp
		binary.BigEndian.PutUint64(header[8:16], 200+batchNum) // maxTimestamp
		binary.BigEndian.PutUint64(header[16:24], 300+batchNum)
		binary.BigEndian.PutUint64(header[24:32], 400+batchNum)
		binary.BigEndian.PutUint64(header[32:40], afterDelayedCount)
		f.batches[batchNum] = append(header, byte(batchNum), 0xab, 0xcd)

		var delayedAcc common.Hash
		if afterDelayedCount > 0 {
			delayedAcc = f.delayedAccs[afterDelayedCount-1]
		}
		accPreimage := append([]byte{}, prevBatchAcc.Bytes()...)
		accPreimage = append(accPreimage, crypto.Keccak256(f.batches[batchNum])...)
		accPreimage = append(accPreimage, delayedAcc.Bytes()...)
		prevBatchAcc = crypto.Keccak256Hash(accPreimage)
		f.batchAccs[batchNum] = prevBatchAcc
		batchNum++
	}
	return f
}

type inboxPreimagesTracker struct {
	InboxTrackerInterface
	fixture      *inboxFixture
	delayedCalls int
	// When set, the acc getters report garbage, to prove the helper checks itself.
	corruptAccs bool
}

func (t *inboxPreimagesTracker) GetBatchCount() (uint64, error) {
	return uint64(len(t.fixture.batches)), nil
}

func (t *inboxPreimagesTracker) GetDelayedCount() (uint64, error) {
	return uint64(len(t.fixture.delayedMsgs)), nil
}

func (t *inboxPreimagesTracker) GetDelayedMessageBytes(_ context.Context, seqNum uint64) ([]byte, error) {
	t.delayedCalls++
	return t.fixture.delayedMsgs[seqNum], nil
}

func (t *inboxPreimagesTracker) GetBatchAcc(seqNum uint64) (common.Hash, error) {
	if t.corruptAccs {
		return common.HexToHash("0xbad"), nil
	}
	return t.fixture.batchAccs[seqNum], nil
}

func (t *inboxPreimagesTracker) GetDelayedAcc(seqNum uint64) (common.Hash, error) {
	if t.corruptAccs {
		return common.HexToHash("0xbad"), nil
	}
	return t.fixture.delayedAccs[seqNum], nil
}

type inboxPreimagesReader struct {
	InboxReaderInterface
	fixture *inboxFixture
	calls   int
}

func (r *inboxPreimagesReader) GetSequencerMessageBytes(_ context.Context, seqNum uint64) ([]byte, common.Hash, error) {
	r.calls++
	return r.fixture.batches[seqNum], common.Hash{}, nil
}

func newInboxPreimagesValidator(f *inboxFixture) (*StatelessBlockValidator, *inboxPreimagesTracker, *inboxPreimagesReader) {
	tracker := &inboxPreimagesTracker{fixture: f}
	reader := &inboxPreimagesReader{fixture: f}
	return &StatelessBlockValidator{inboxTracker: tracker, inboxReader: reader}, tracker, reader
}

// resolve stands in for the replay's preimage oracle: it can only look bytes up by their hash.
func resolve(t *testing.T, preimages daprovider.PreimagesMap, hash common.Hash) []byte {
	t.Helper()
	bucket, ok := preimages[arbutil.Keccak256PreimageType]
	if !ok {
		t.Fatal("no keccak256 preimages recorded")
	}
	value, ok := bucket[hash]
	if !ok {
		t.Fatalf("no preimage recorded for %v", hash)
	}
	if got := crypto.Keccak256Hash(value); got != hash {
		t.Fatalf("preimage for %v hashes to %v", hash, got)
	}
	return value
}

func keccakBucket(t *testing.T, preimages daprovider.PreimagesMap) map[common.Hash][]byte {
	t.Helper()
	bucket, ok := preimages[arbutil.Keccak256PreimageType]
	if !ok {
		t.Fatal("no keccak256 preimages recorded")
	}
	return bucket
}

// Walks from a sequencer inbox accumulator down to the batch bytes using only the recorded
// preimages, the way a MEL0 replay must.
func TestRecordInboxPreimagesClosesBatchLoop(t *testing.T) {
	f := buildInboxFixture(t, []uint64{0, 2}, 3)
	v, _, _ := newInboxPreimagesValidator(f)
	preimages := make(daprovider.PreimagesMap)
	if err := v.RecordInboxPreimages(t.Context(), preimages, []uint64{0, 1}, nil); err != nil {
		t.Fatalf("RecordInboxPreimages: %v", err)
	}
	for _, batchNum := range []uint64{0, 1} {
		// Start where the replay starts: the raw word read out of sequencerInboxAccs.
		accPreimage := resolve(t, preimages, f.batchAccs[batchNum])
		if len(accPreimage) != 3*common.HashLength {
			t.Fatalf("batch %d acc preimage is %d bytes, want 96", batchNum, len(accPreimage))
		}
		if batchNum > 0 {
			beforeAcc := common.BytesToHash(accPreimage[:32])
			if beforeAcc != f.batchAccs[batchNum-1] {
				t.Fatalf("batch %d beforeAcc is %v, want %v", batchNum, beforeAcc, f.batchAccs[batchNum-1])
			}
		}
		dataHash := common.BytesToHash(accPreimage[32:64])
		postedData := resolve(t, preimages, dataHash)
		if string(postedData) != string(f.batches[batchNum]) {
			t.Fatalf("batch %d resolved to the wrong bytes", batchNum)
		}
	}
	// Batch 1 reads 2 delayed messages, so its acc must name delayedInboxAccs[1].
	accPreimage := resolve(t, preimages, f.batchAccs[1])
	if delayedAcc := common.BytesToHash(accPreimage[64:]); delayedAcc != f.delayedAccs[1] {
		t.Fatalf("batch 1 delayedAcc is %v, want %v", delayedAcc, f.delayedAccs[1])
	}
}

// Walks from a delayed inbox accumulator down to the L2 message body using only the preimages.
func TestRecordInboxPreimagesClosesDelayedLoop(t *testing.T) {
	f := buildInboxFixture(t, nil, 3)
	v, _, _ := newInboxPreimagesValidator(f)
	preimages := make(daprovider.PreimagesMap)
	if err := v.RecordInboxPreimages(t.Context(), preimages, nil, []uint64{0, 2}); err != nil {
		t.Fatalf("RecordInboxPreimages: %v", err)
	}
	for _, delayedNum := range []uint64{0, 2} {
		accPreimage := resolve(t, preimages, f.delayedAccs[delayedNum])
		if len(accPreimage) != 2*common.HashLength {
			t.Fatalf("delayed %d acc preimage is %d bytes, want 64", delayedNum, len(accPreimage))
		}
		prevAcc, msgHash, err := mel.SplitPreimage(accPreimage)
		if err != nil {
			t.Fatalf("splitting delayed %d acc preimage: %v", delayedNum, err)
		}
		var wantPrev common.Hash
		if delayedNum > 0 {
			wantPrev = f.delayedAccs[delayedNum-1]
		}
		if prevAcc != wantPrev {
			t.Fatalf("delayed %d prevAcc is %v, want %v", delayedNum, prevAcc, wantPrev)
		}
		msgHashPreimage := resolve(t, preimages, msgHash)
		if len(msgHashPreimage) != 133 {
			t.Fatalf("delayed %d messageHash preimage is %d bytes, want 133", delayedNum, len(msgHashPreimage))
		}
		// The last word of the tuple is messageDataHash; that is the only route to the body.
		l2msg := resolve(t, preimages, common.BytesToHash(msgHashPreimage[101:]))
		want := testDelayedMessage(delayedNum).L2msg
		if string(l2msg) != string(want) {
			t.Fatalf("delayed %d body resolved to %x, want %x", delayedNum, l2msg, want)
		}
	}
	// The serialized form must NOT be recorded: its hash is committed to nowhere on chain.
	bucket := keccakBucket(t, preimages)
	if _, ok := bucket[crypto.Keccak256Hash(f.delayedMsgs[0])]; ok {
		t.Fatal("serialized delayed message recorded under an uncommitted key")
	}
	if len(bucket) != 6 {
		t.Fatalf("expected 3 preimages per message, got %d total", len(bucket))
	}
}

// Pins the packing to the accumulator math MEL already relies on; if they diverge, a replay walking
// delayedInboxAccs resolves the messageHash to nothing.
func TestBridgeMessageHashPreimageMatchesAccumulator(t *testing.T) {
	msg := testDelayedMessage(3)
	beforeAcc := common.HexToHash("0xfeed")
	msgHashPreimage, err := msg.BridgeMessageHashPreimage()
	if err != nil {
		t.Fatalf("BridgeMessageHashPreimage: %v", err)
	}
	if len(msgHashPreimage) != 133 {
		t.Fatalf("expected a 133 byte packing, got %d", len(msgHashPreimage))
	}
	delayed := &mel.DelayedInboxMessage{BeforeInboxAcc: beforeAcc, Message: msg}
	want := delayed.AfterInboxAcc()
	got := crypto.Keccak256Hash(beforeAcc.Bytes(), crypto.Keccak256(msgHashPreimage))
	if got != want {
		t.Fatalf("accumulator mismatch: got %s, want %s", got.Hex(), want.Hex())
	}
}

// A preimage under a key the accumulators do not commit to is worse than none.
func TestRecordInboxPreimagesRejectsAccumulatorMismatch(t *testing.T) {
	t.Run("batch", func(t *testing.T) {
		f := buildInboxFixture(t, []uint64{0}, 0)
		v, tracker, _ := newInboxPreimagesValidator(f)
		tracker.corruptAccs = true
		preimages := make(daprovider.PreimagesMap)
		err := v.RecordInboxPreimages(t.Context(), preimages, []uint64{0}, nil)
		if err == nil {
			t.Fatal("expected an error when the rebuilt batch acc disagrees")
		}
		if !strings.Contains(err.Error(), "rebuilt batch acc") {
			t.Fatalf("failed for the wrong reason: %v", err)
		}
		if len(preimages) != 0 {
			t.Fatal("nothing should be recorded when the rebuild disagrees")
		}
	})
	t.Run("delayed", func(t *testing.T) {
		f := buildInboxFixture(t, nil, 1)
		v, tracker, _ := newInboxPreimagesValidator(f)
		tracker.corruptAccs = true
		preimages := make(daprovider.PreimagesMap)
		err := v.RecordInboxPreimages(t.Context(), preimages, nil, []uint64{0})
		if err == nil {
			t.Fatal("expected an error when the rebuilt delayed acc disagrees")
		}
		if !strings.Contains(err.Error(), "rebuilt delayed acc") {
			t.Fatalf("failed for the wrong reason: %v", err)
		}
		if len(preimages) != 0 {
			t.Fatal("nothing should be recorded when the rebuild disagrees")
		}
	})
}

func TestRecordInboxPreimagesDeduplicatesAndValidates(t *testing.T) {
	t.Run("nil map is rejected", func(t *testing.T) {
		f := buildInboxFixture(t, []uint64{0}, 0)
		v, _, _ := newInboxPreimagesValidator(f)
		err := v.RecordInboxPreimages(t.Context(), nil, []uint64{0}, nil)
		if !errors.Is(err, ErrNoPreimagesDestination) {
			t.Fatalf("want ErrNoPreimagesDestination for a nil map, got %v", err)
		}
	})
	t.Run("batch past the end is rejected", func(t *testing.T) {
		f := buildInboxFixture(t, []uint64{0}, 0)
		v, _, _ := newInboxPreimagesValidator(f)
		preimages := make(daprovider.PreimagesMap)
		err := v.RecordInboxPreimages(t.Context(), preimages, []uint64{1}, nil)
		if !errors.Is(err, ErrBatchNotFound) {
			t.Fatalf("want ErrBatchNotFound for an unposted batch, got %v", err)
		}
	})
	t.Run("delayed message past the end is rejected", func(t *testing.T) {
		// Without the bound check this reaches the tracker and fails as a storage miss,
		// naming neither the index nor a cause a caller can match on.
		f := buildInboxFixture(t, nil, 2)
		v, _, _ := newInboxPreimagesValidator(f)
		preimages := make(daprovider.PreimagesMap)
		err := v.RecordInboxPreimages(t.Context(), preimages, nil, []uint64{2})
		if !errors.Is(err, ErrDelayedMessageNotFound) {
			t.Fatalf("want ErrDelayedMessageNotFound for an untracked delayed message, got %v", err)
		}
		if len(preimages) != 0 {
			t.Fatal("a rejected request must record nothing")
		}
	})
	t.Run("repeated batch is fetched once", func(t *testing.T) {
		f := buildInboxFixture(t, []uint64{0}, 0)
		v, _, reader := newInboxPreimagesValidator(f)
		preimages := make(daprovider.PreimagesMap)
		if err := v.RecordInboxPreimages(t.Context(), preimages, []uint64{0, 0, 0}, nil); err != nil {
			t.Fatalf("RecordInboxPreimages: %v", err)
		}
		if got := len(keccakBucket(t, preimages)); got != 2 {
			t.Fatalf("expected 2 preimages, got %d", got)
		}
		// The map collapses duplicates anyway; what matters is not paying for the reads.
		if reader.calls != 1 {
			t.Fatalf("expected 1 batch read, got %d", reader.calls)
		}
	})
	t.Run("repeated delayed message is fetched once", func(t *testing.T) {
		f := buildInboxFixture(t, nil, 1)
		v, tracker, _ := newInboxPreimagesValidator(f)
		preimages := make(daprovider.PreimagesMap)
		if err := v.RecordInboxPreimages(t.Context(), preimages, nil, []uint64{0, 0}); err != nil {
			t.Fatalf("RecordInboxPreimages: %v", err)
		}
		if tracker.delayedCalls != 1 {
			t.Fatalf("expected 1 delayed message read, got %d", tracker.delayedCalls)
		}
	})
	t.Run("no indices is a no-op", func(t *testing.T) {
		f := buildInboxFixture(t, []uint64{0}, 0)
		v, _, reader := newInboxPreimagesValidator(f)
		preimages := make(daprovider.PreimagesMap)
		if err := v.RecordInboxPreimages(t.Context(), preimages, nil, nil); err != nil {
			t.Fatalf("RecordInboxPreimages: %v", err)
		}
		if reader.calls != 0 {
			t.Fatalf("expected no reads, got %d", reader.calls)
		}
	})
	t.Run("merges into an existing map", func(t *testing.T) {
		f := buildInboxFixture(t, []uint64{1}, 1)
		v, _, _ := newInboxPreimagesValidator(f)
		existing := common.HexToHash("0xabc")
		preimages := daprovider.PreimagesMap{
			arbutil.Keccak256PreimageType: {existing: []byte("kept")},
		}
		if err := v.RecordInboxPreimages(t.Context(), preimages, []uint64{0}, []uint64{0}); err != nil {
			t.Fatalf("RecordInboxPreimages: %v", err)
		}
		bucket := keccakBucket(t, preimages)
		if string(bucket[existing]) != "kept" {
			t.Fatal("pre-existing preimage was clobbered")
		}
		// 1 kept + 2 for the batch + 3 for the delayed message.
		if len(bucket) != 6 {
			t.Fatalf("expected 6 preimages, got %d", len(bucket))
		}
	})
}
