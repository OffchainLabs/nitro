// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbostypes

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/util/arbmath"
)

const (
	L1MessageType_L2Message             = 3
	L1MessageType_EndOfBlock            = 6
	L1MessageType_L2FundedByL1          = 7
	L1MessageType_RollupEvent           = 8
	L1MessageType_SubmitRetryable       = 9
	L1MessageType_BatchForGasEstimation = 10 // probably won't use this in practice
	L1MessageType_Initialize            = 11
	L1MessageType_EthDeposit            = 12
	L1MessageType_BatchPostingReport    = 13
	L1MessageType_Invalid               = 0xFF
)

const MaxL2MessageSize = 256 * 1024

func ValidateMaxTxDataSize(maxTxDataSize uint64) error {
	// tighter limit https://github.com/OffchainLabs/nitro/commit/ed015e752d7d24e59ec9e6f894fe1a26ffa19036
	// The default block gas limit can fit 1523 txs
	// Each Tx adds an 8-byte of length prefix.
	// 50K is enough to add 1523 times 8 bytes and still stay in an L2 message
	const maxConfigurableTxDataSize = MaxL2MessageSize - 50000
	if maxTxDataSize > maxConfigurableTxDataSize {
		return fmt.Errorf("max-tx-data-size %d exceeds maximum allowed value of %d", maxTxDataSize, maxConfigurableTxDataSize)
	}
	return nil
}

type L1IncomingMessageHeader struct {
	Kind        uint8          `json:"kind"`
	Poster      common.Address `json:"sender"`
	BlockNumber uint64         `json:"blockNumber"`
	Timestamp   uint64         `json:"timestamp"`
	RequestId   *common.Hash   `json:"requestId" rlp:"nilList"`
	L1BaseFee   *big.Int       `json:"baseFeeL1"`
}

func (h L1IncomingMessageHeader) SeqNum() (uint64, error) {
	if h.RequestId == nil {
		return 0, errors.New("no requestId")
	}
	seqNumBig := h.RequestId.Big()
	if !seqNumBig.IsUint64() {
		return 0, errors.New("bad requestId")
	}
	return seqNumBig.Uint64(), nil
}

type BatchDataStats struct {
	Length   uint64 `json:"length"`
	NonZeros uint64 `json:"nonzeros"`
}

type L1IncomingMessage struct {
	Header *L1IncomingMessageHeader `json:"header"`
	L2msg  []byte                   `json:"l2Msg"`

	// Only used for `L1MessageType_BatchPostingReport`
	// note: the legacy field is used in json to support older clients
	// in rlp it's used to distinguish old from new (old will load into first arg)
	LegacyBatchGasCost *uint64         `json:"batchGasCost,omitempty" rlp:"optional"`
	BatchDataStats     *BatchDataStats `json:"batchDataTokens,omitempty" rlp:"optional"`
}

var EmptyTestIncomingMessage = L1IncomingMessage{
	Header: &L1IncomingMessageHeader{},
}

var TestIncomingMessageWithRequestId = L1IncomingMessage{
	Header: &L1IncomingMessageHeader{
		Kind:      L1MessageType_Invalid,
		RequestId: &common.Hash{},
		L1BaseFee: big.NewInt(0),
	},
}

var InvalidL1Message = &L1IncomingMessage{
	Header: &L1IncomingMessageHeader{
		Kind: L1MessageType_Invalid,
	},
	L2msg: []byte{},
}

func (msg *L1IncomingMessage) Serialize() ([]byte, error) {
	wr := &bytes.Buffer{}
	if err := wr.WriteByte(msg.Header.Kind); err != nil {
		return nil, err
	}

	if err := util.AddressTo256ToWriter(msg.Header.Poster, wr); err != nil {
		return nil, err
	}

	if err := util.Uint64ToWriter(msg.Header.BlockNumber, wr); err != nil {
		return nil, err
	}

	if err := util.Uint64ToWriter(msg.Header.Timestamp, wr); err != nil {
		return nil, err
	}

	if msg.Header.RequestId == nil {
		return nil, errors.New("cannot serialize L1IncomingMessage without RequestId")
	}
	requestId := *msg.Header.RequestId
	if err := util.HashToWriter(requestId, wr); err != nil {
		return nil, err
	}

	var l1BaseFeeHash common.Hash
	if msg.Header.L1BaseFee == nil {
		return nil, errors.New("cannot serialize L1IncomingMessage without L1BaseFee")
	}
	l1BaseFeeHash = common.BigToHash(msg.Header.L1BaseFee)
	if err := util.HashToWriter(l1BaseFeeHash, wr); err != nil {
		return nil, err
	}

	if _, err := wr.Write(msg.L2msg); err != nil {
		return nil, err
	}

	return wr.Bytes(), nil
}

// kind 1 + sender 20 + blockNumber 8 + timestamp 8 + inboxSeqNum 32 + baseFeeL1 32 + dataHash 32.
const bridgeMessageHashPreimageLength = 133

// BridgeMessageHashPreimage returns the preimage of Messages.messageHash, which delayedInboxAccs
// commits to. Unlike Serialize, the poster is 20 bytes and the body is replaced by keccak256(L2msg).
func (msg *L1IncomingMessage) BridgeMessageHashPreimage() ([]byte, error) {
	if msg.Header.RequestId == nil {
		return nil, errors.New("cannot hash L1IncomingMessage without RequestId")
	}
	if msg.Header.L1BaseFee == nil {
		return nil, errors.New("cannot hash L1IncomingMessage without L1BaseFee")
	}
	preimage := make([]byte, 0, bridgeMessageHashPreimageLength)
	preimage = append(preimage, msg.Header.Kind)
	preimage = append(preimage, msg.Header.Poster.Bytes()...)
	preimage = append(preimage, arbmath.UintToBytes(msg.Header.BlockNumber)...)
	preimage = append(preimage, arbmath.UintToBytes(msg.Header.Timestamp)...)
	// The Bridge's inboxSeqNum is what nitro carries as the RequestId.
	preimage = append(preimage, msg.Header.RequestId.Bytes()...)
	preimage = append(preimage, arbmath.U256Bytes(msg.Header.L1BaseFee)...)
	preimage = append(preimage, crypto.Keccak256(msg.L2msg)...)
	return preimage, nil
}

func (msg *L1IncomingMessage) Equals(other *L1IncomingMessage) bool {
	return msg.Header.Equals(other.Header) && bytes.Equal(msg.L2msg, other.L2msg)
}

func hashesEqual(ha, hb *common.Hash) bool {
	if (ha == nil) != (hb == nil) {
		return false
	}
	return (ha == nil && hb == nil) || *ha == *hb
}

func (h *L1IncomingMessageHeader) Equals(other *L1IncomingMessageHeader) bool {
	// These are all non-pointer types so it's safe to use the == operator
	return h.Kind == other.Kind &&
		h.Poster == other.Poster &&
		h.BlockNumber == other.BlockNumber &&
		h.Timestamp == other.Timestamp &&
		hashesEqual(h.RequestId, other.RequestId) &&
		arbmath.BigEquals(h.L1BaseFee, other.L1BaseFee)
}

func GetDataStats(data []byte) *BatchDataStats {
	nonZeros := uint64(0)
	for _, b := range data {
		if b != 0 {
			nonZeros += 1
		}
	}
	return &BatchDataStats{
		Length:   uint64(len(data)),
		NonZeros: nonZeros,
	}
}

func LegacyCostForStats(stats *BatchDataStats) uint64 {
	gas := params.TxDataZeroGas*(stats.Length-stats.NonZeros) + params.TxDataNonZeroGasEIP2028*stats.NonZeros
	// the poster also pays to keccak the batch and place it and a batch-posting report into the inbox
	keccakWords := arbmath.WordsForBytes(stats.Length)
	gas += params.Keccak256Gas + (keccakWords * params.Keccak256WordGas)
	gas += 2 * params.SstoreSetGasEIP2200
	return gas
}

// IsBatchGasFieldsMissing returns true for only L1MessageType_BatchPostingReport when batch gas fields are not filled in
func (msg *L1IncomingMessage) IsBatchGasFieldsMissing() bool {
	if msg.Header.Kind != L1MessageType_BatchPostingReport {
		return false
	}
	if msg.BatchDataStats != nil && msg.LegacyBatchGasCost != nil {
		return false
	}
	return true
}

func (msg *L1IncomingMessage) FillInBatchGasFields(batchFetcher FallibleBatchFetcher) error {
	return msg.FillInBatchGasFieldsWithParentBlock(FromFallibleBatchFetcher(batchFetcher), msg.Header.BlockNumber)
}

func (msg *L1IncomingMessage) ResetLegacyCostFromBatchStats() {
	if msg.BatchDataStats == nil {
		if msg.LegacyBatchGasCost != nil {
			msg.LegacyBatchGasCost = nil
		}
		return
	}
	legacyCost := LegacyCostForStats(msg.BatchDataStats)
	if msg.LegacyBatchGasCost == nil || *msg.LegacyBatchGasCost != legacyCost {
		msg.LegacyBatchGasCost = &legacyCost
	}
}

func (msg *L1IncomingMessage) FillInBatchGasFieldsWithParentBlock(batchFetcher FallibleBatchFetcherWithParentBlock, parentChainBlockNumber uint64) error {
	if batchFetcher == nil || !msg.IsBatchGasFieldsMissing() {
		return nil
	}
	if msg.BatchDataStats == nil {
		_, _, batchHash, batchNum, _, _, err := ParseBatchPostingReportMessageFields(bytes.NewReader(msg.L2msg))
		if err != nil {
			return fmt.Errorf("failed to parse batch posting report: %w", err)
		}
		batchData, err := batchFetcher(batchNum, parentChainBlockNumber)
		if err != nil {
			if msg.LegacyBatchGasCost == nil {
				return fmt.Errorf("failed to fetch batch mentioned by batch posting report: %w", err)
			}
			// Pre-arbos50, LegacyBatchGasCost and BatchDataStats are interchangeable.
			// Post-arbos50, BatchDataStats is required. However, this code doesn't
			// know which arbos version applies to the current block.
			//
			// Since we already have LegacyBatchGasCost, we don't return an error here.
			// Instead, we assume this is a pre-arbos50 block and proceed without
			// BatchDataStats. If that assumption is wrong (i.e. this is actually
			// post-arbos50), createBatchPostingReportTransaction will detect the
			// missing BatchDataStats and fail there, since it does know the arbos
			// version. In practice, any node that supports arbos50 populates both
			// fields together, so this fallback path should not be reached.
			log.Warn("Failed reading batch data for filling message - leaving BatchDataStats empty")
			return nil
		} else {
			gotHash := crypto.Keccak256Hash(batchData)
			if gotHash != batchHash {
				return fmt.Errorf("batch fetcher returned incorrect data hash %v (wanted %v for batch %v)", gotHash, batchHash, batchNum)
			}
			msg.BatchDataStats = GetDataStats(batchData)
		}
	}

	msg.ResetLegacyCostFromBatchStats()
	return nil
}

func (msg *L1IncomingMessage) PastBatchesRequired() ([]uint64, error) {
	if msg.Header.Kind != L1MessageType_BatchPostingReport {
		return nil, nil
	}
	_, _, _, batchNum, _, _, err := ParseBatchPostingReportMessageFields(bytes.NewReader(msg.L2msg))
	if err != nil {
		return nil, fmt.Errorf("failed to parse batch posting report: %w", err)
	}
	return []uint64{batchNum}, nil
}

func ParseIncomingL1Message(rd io.Reader, batchFetcher FallibleBatchFetcher) (*L1IncomingMessage, error) {
	var kindBuf [1]byte
	_, err := rd.Read(kindBuf[:])
	if err != nil {
		return nil, err
	}
	kind := kindBuf[0]

	sender, err := util.AddressFrom256FromReader(rd)
	if err != nil {
		return nil, err
	}

	blockNumber, err := util.Uint64FromReader(rd)
	if err != nil {
		return nil, err
	}

	timestamp, err := util.Uint64FromReader(rd)
	if err != nil {
		return nil, err
	}

	requestId, err := util.HashFromReader(rd)
	if err != nil {
		return nil, err
	}

	baseFeeL1, err := util.HashFromReader(rd)
	if err != nil {
		return nil, err
	}

	data, err := io.ReadAll(rd)
	if err != nil {
		return nil, err
	}

	msg := &L1IncomingMessage{
		Header: &L1IncomingMessageHeader{
			Kind:        kind,
			Poster:      sender,
			BlockNumber: blockNumber,
			Timestamp:   timestamp,
			RequestId:   &requestId,
			L1BaseFee:   baseFeeL1.Big(),
		},
		L2msg:              data,
		LegacyBatchGasCost: nil,
		BatchDataStats:     nil,
	}
	err = msg.FillInBatchGasFields(batchFetcher)
	if err != nil {
		return nil, err
	}
	return msg, nil
}

type FallibleBatchFetcherWithParentBlock func(batchNum uint64, parentChainBlock uint64) ([]byte, error)

type FallibleBatchFetcher func(batchNum uint64) ([]byte, error)

// Wraps FallibleBatchFetcher into FallibleBatchFetcherWithParentBlock to ignore parentChainBlock
func FromFallibleBatchFetcher(f FallibleBatchFetcher) FallibleBatchFetcherWithParentBlock {
	return func(batchNum uint64, _ uint64) ([]byte, error) {
		return f(batchNum)
	}
}

type ParsedInitMessage struct {
	ChainId          *big.Int
	InitialL1BaseFee *big.Int

	// These may be nil
	ChainConfig           *params.ChainConfig
	SerializedChainConfig []byte
}

// The initial L1 pricing basefee starts at 50 GWei unless set in the init message
var DefaultInitialL1BaseFee = big.NewInt(50 * params.GWei)

var TestInitMessage = &ParsedInitMessage{
	ChainId:          chaininfo.ArbitrumDevTestChainConfig().ChainID,
	InitialL1BaseFee: DefaultInitialL1BaseFee,
}

// ParseInitMessage returns the chain id on success
func (msg *L1IncomingMessage) ParseInitMessage() (*ParsedInitMessage, error) {
	if msg.Header.Kind != L1MessageType_Initialize {
		return nil, fmt.Errorf("invalid init message kind %v", msg.Header.Kind)
	}
	basefee := new(big.Int).Set(DefaultInitialL1BaseFee)
	var chainConfig params.ChainConfig
	var chainId *big.Int
	if len(msg.L2msg) == 32 {
		chainId = new(big.Int).SetBytes(msg.L2msg[:32])
		return &ParsedInitMessage{chainId, basefee, nil, nil}, nil
	}
	if len(msg.L2msg) > 32 {
		chainId = new(big.Int).SetBytes(msg.L2msg[:32])
		version := msg.L2msg[32]
		reader := bytes.NewReader(msg.L2msg[33:])
		switch version {
		case 1:
			var err error
			basefee, err = util.Uint256FromReader(reader)
			if err != nil {
				return nil, err
			}
			fallthrough
		case 0:
			serializedChainConfig, err := io.ReadAll(reader)
			if err != nil {
				return nil, err
			}
			err = json.Unmarshal(serializedChainConfig, &chainConfig)
			if err != nil {
				return nil, fmt.Errorf("failed to parse init message, err: %w, message data: %v", err, string(msg.L2msg))
			}
			return &ParsedInitMessage{chainId, basefee, &chainConfig, serializedChainConfig}, nil
		}
	}
	return nil, fmt.Errorf("invalid init message data %v", string(msg.L2msg))
}

func ParseBatchPostingReportMessageFields(rd io.Reader) (*big.Int, common.Address, common.Hash, uint64, *big.Int, uint64, error) {
	batchTimestamp, err := util.HashFromReader(rd)
	if err != nil {
		return nil, common.Address{}, common.Hash{}, 0, nil, 0, err
	}
	batchPosterAddr, err := util.AddressFromReader(rd)
	if err != nil {
		return nil, common.Address{}, common.Hash{}, 0, nil, 0, err
	}
	dataHash, err := util.HashFromReader(rd)
	if err != nil {
		return nil, common.Address{}, common.Hash{}, 0, nil, 0, err
	}
	batchNum, err := util.HashFromReader(rd)
	if err != nil {
		return nil, common.Address{}, common.Hash{}, 0, nil, 0, err
	}
	l1BaseFee, err := util.HashFromReader(rd)
	if err != nil {
		return nil, common.Address{}, common.Hash{}, 0, nil, 0, err
	}
	extraGas, err := util.Uint64FromReader(rd)
	if errors.Is(err, io.EOF) {
		// This field isn't always present
		extraGas = 0
		err = nil
	}
	if err != nil {
		return nil, common.Address{}, common.Hash{}, 0, nil, 0, err
	}
	batchNumBig := batchNum.Big()
	if !batchNumBig.IsUint64() {
		return nil, common.Address{}, common.Hash{}, 0, nil, 0, fmt.Errorf("batch number %v is not a uint64", batchNumBig)
	}
	return batchTimestamp.Big(), batchPosterAddr, dataHash, batchNumBig.Uint64(), l1BaseFee.Big(), extraGas, nil
}
