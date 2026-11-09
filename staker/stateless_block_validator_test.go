// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package staker

import (
	"context"
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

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
		L2msg: []byte{byte(seqNum), 0xde, 0xad, 0xbe, 0xef}, // #nosec G115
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
		require.NoError(t, err)
		f.delayedMsgs[i] = serialized
		delayed := &mel.DelayedInboxMessage{BeforeInboxAcc: prevDelayedAcc, Message: msg}
		prevDelayedAcc = delayed.AfterInboxAcc()
		f.delayedAccs[i] = prevDelayedAcc
	}
	// Batch chain: acc = keccak(beforeAcc || dataHash || delayedAcc), per AbsBridge.
	var prevBatchAcc common.Hash
	var batchNum uint64
	for _, afterDelayedCount := range afterDelayedCounts {
		require.LessOrEqual(t, afterDelayedCount, numDelayed, "batch %d reads more delayed messages than the fixture has", batchNum)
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
	value, ok := keccakBucket(t, preimages)[hash]
	require.True(t, ok, "no preimage recorded for %v", hash)
	require.Equal(t, hash, crypto.Keccak256Hash(value), "preimage recorded under the wrong hash")
	return value
}

func keccakBucket(t *testing.T, preimages daprovider.PreimagesMap) map[common.Hash][]byte {
	t.Helper()
	bucket, ok := preimages[arbutil.Keccak256PreimageType]
	require.True(t, ok, "no keccak256 preimages recorded")
	return bucket
}

// Walks from a sequencer inbox accumulator down to the batch bytes using only the recorded
// preimages, the way a MEL0 replay must.
func TestRecordInboxPreimages_BatchPreimages(t *testing.T) {
	afterDelayedCounts := []uint64{0, 2}
	f := buildInboxFixture(t, afterDelayedCounts, 3)
	v, _, _ := newInboxPreimagesValidator(f)
	preimages := make(daprovider.PreimagesMap)
	batchNums := []uint64{0, 1}
	require.NoError(t, v.RecordInboxPreimages(t.Context(), preimages, batchNums, nil))
	for _, batchNum := range batchNums {
		// Start where the replay starts: the raw word read out of sequencerInboxAccs.
		accPreimage := resolve(t, preimages, f.batchAccs[batchNum])
		beforeAcc, dataHash, delayedAcc, err := mel.SplitBatchAccPreimage(accPreimage)
		require.NoError(t, err)
		var wantBeforeAcc common.Hash
		if batchNum > 0 {
			wantBeforeAcc = f.batchAccs[batchNum-1]
		}
		require.Equal(t, wantBeforeAcc, beforeAcc, "batch %d beforeAcc", batchNum)
		require.Equal(t, f.batches[batchNum], resolve(t, preimages, dataHash), "batch %d posted data", batchNum)
		var wantDelayedAcc common.Hash
		if afterDelayedCount := afterDelayedCounts[batchNum]; afterDelayedCount > 0 {
			wantDelayedAcc = f.delayedAccs[afterDelayedCount-1]
		}
		require.Equal(t, wantDelayedAcc, delayedAcc, "batch %d delayedAcc", batchNum)
	}
}

// Walks from a delayed inbox accumulator down to the L2 message body using only the preimages.
func TestRecordInboxPreimages_DelayedPreimages(t *testing.T) {
	f := buildInboxFixture(t, nil, 3)
	v, _, _ := newInboxPreimagesValidator(f)
	preimages := make(daprovider.PreimagesMap)
	delayedMsgNums := []uint64{0, 2}
	require.NoError(t, v.RecordInboxPreimages(t.Context(), preimages, nil, delayedMsgNums))
	for _, delayedMsgNum := range delayedMsgNums {
		accPreimage := resolve(t, preimages, f.delayedAccs[delayedMsgNum])
		prevAcc, msgHash, err := mel.SplitDelayedAccPreimage(accPreimage)
		require.NoError(t, err)
		var wantPrevAcc common.Hash
		if delayedMsgNum > 0 {
			wantPrevAcc = f.delayedAccs[delayedMsgNum-1]
		}
		require.Equal(t, wantPrevAcc, prevAcc, "delayed %d prevAcc", delayedMsgNum)
		msgHashPreimage := resolve(t, preimages, msgHash)
		require.Len(t, msgHashPreimage, mel.DelayedMessageHashPreimageLength, "delayed %d messageHash preimage", delayedMsgNum)
		// The last word of the tuple is messageDataHash; that is the only route to the body.
		l2msg := resolve(t, preimages, common.BytesToHash(msgHashPreimage[mel.DelayedMessageHashDataHashOffset:]))
		require.Equal(t, testDelayedMessage(delayedMsgNum).L2msg, l2msg, "delayed %d body", delayedMsgNum)
	}
	// The serialized form must NOT be recorded: its hash is committed to nowhere on chain.
	bucket := keccakBucket(t, preimages)
	require.NotContains(t, bucket, crypto.Keccak256Hash(f.delayedMsgs[0]), "serialized delayed message recorded under an uncommitted key")
	require.Len(t, bucket, 6, "expected 3 preimages per message")
}

// A preimage under a key the accumulators do not commit to is worse than none.
func TestRecordInboxPreimages_AccumulatorMismatch(t *testing.T) {
	t.Run("batch", func(t *testing.T) {
		f := buildInboxFixture(t, []uint64{0}, 0)
		v, tracker, _ := newInboxPreimagesValidator(f)
		tracker.corruptAccs = true
		preimages := make(daprovider.PreimagesMap)
		batchNums := []uint64{0}
		err := v.RecordInboxPreimages(t.Context(), preimages, batchNums, nil)
		require.ErrorIs(t, err, ErrAccumulatorMismatch)
		require.Empty(t, preimages, "nothing should be recorded when the rebuild disagrees")
	})
	t.Run("delayed", func(t *testing.T) {
		f := buildInboxFixture(t, nil, 1)
		v, tracker, _ := newInboxPreimagesValidator(f)
		tracker.corruptAccs = true
		preimages := make(daprovider.PreimagesMap)
		delayedMsgNums := []uint64{0}
		err := v.RecordInboxPreimages(t.Context(), preimages, nil, delayedMsgNums)
		require.ErrorIs(t, err, ErrAccumulatorMismatch)
		require.Empty(t, preimages, "nothing should be recorded when the rebuild disagrees")
	})
}

func TestRecordInboxPreimages_DeduplicatesAndValidates(t *testing.T) {
	t.Run("nil map is rejected", func(t *testing.T) {
		f := buildInboxFixture(t, []uint64{0}, 0)
		v, _, _ := newInboxPreimagesValidator(f)
		var preimages daprovider.PreimagesMap
		batchNums := []uint64{0}
		err := v.RecordInboxPreimages(t.Context(), preimages, batchNums, nil)
		require.ErrorIs(t, err, ErrNoPreimagesDestination)
	})
	t.Run("batch past the end is rejected", func(t *testing.T) {
		f := buildInboxFixture(t, []uint64{0}, 0)
		v, _, _ := newInboxPreimagesValidator(f)
		preimages := make(daprovider.PreimagesMap)
		batchNums := []uint64{1}
		err := v.RecordInboxPreimages(t.Context(), preimages, batchNums, nil)
		require.ErrorIs(t, err, ErrBatchNotFound)
	})
	t.Run("delayed message past the end is rejected", func(t *testing.T) {
		// Without the bound check this reaches the tracker and fails as a storage miss,
		// naming neither the index nor a cause a caller can match on.
		f := buildInboxFixture(t, nil, 2)
		v, _, _ := newInboxPreimagesValidator(f)
		preimages := make(daprovider.PreimagesMap)
		delayedMsgNums := []uint64{2}
		err := v.RecordInboxPreimages(t.Context(), preimages, nil, delayedMsgNums)
		require.ErrorIs(t, err, ErrDelayedMessageNotFound)
		require.Empty(t, preimages, "a rejected request must record nothing")
	})
	t.Run("repeated batch is fetched once", func(t *testing.T) {
		f := buildInboxFixture(t, []uint64{0}, 0)
		v, _, reader := newInboxPreimagesValidator(f)
		preimages := make(daprovider.PreimagesMap)
		batchNums := []uint64{0, 0, 0}
		require.NoError(t, v.RecordInboxPreimages(t.Context(), preimages, batchNums, nil))
		require.Len(t, keccakBucket(t, preimages), 2)
		// The map collapses duplicates anyway; what matters is not paying for the reads.
		require.Equal(t, 1, reader.calls)
	})
	t.Run("repeated delayed message is fetched once", func(t *testing.T) {
		f := buildInboxFixture(t, nil, 1)
		v, tracker, _ := newInboxPreimagesValidator(f)
		preimages := make(daprovider.PreimagesMap)
		delayedMsgNums := []uint64{0, 0}
		require.NoError(t, v.RecordInboxPreimages(t.Context(), preimages, nil, delayedMsgNums))
		require.Equal(t, 1, tracker.delayedCalls)
	})
	t.Run("no indices is a no-op", func(t *testing.T) {
		f := buildInboxFixture(t, []uint64{0}, 0)
		v, _, reader := newInboxPreimagesValidator(f)
		preimages := make(daprovider.PreimagesMap)
		require.NoError(t, v.RecordInboxPreimages(t.Context(), preimages, nil, nil))
		require.Zero(t, reader.calls)
	})
	t.Run("merges into an existing map", func(t *testing.T) {
		f := buildInboxFixture(t, []uint64{1}, 1)
		v, _, _ := newInboxPreimagesValidator(f)
		existing := common.HexToHash("0xabc")
		preimages := daprovider.PreimagesMap{
			arbutil.Keccak256PreimageType: {existing: []byte("kept")},
		}
		batchNums := []uint64{0}
		delayedMsgNums := []uint64{0}
		require.NoError(t, v.RecordInboxPreimages(t.Context(), preimages, batchNums, delayedMsgNums))
		bucket := keccakBucket(t, preimages)
		require.Equal(t, []byte("kept"), bucket[existing], "pre-existing preimage was clobbered")
		// 1 kept + 2 for the batch + 3 for the delayed message.
		require.Len(t, bucket, 6)
	})
}
