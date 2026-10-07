// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package transactionfeed

import (
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/metrics"

	"github.com/offchainlabs/nitro/util/arbmath"
)

var messageBuildFailedCounter = metrics.NewRegisteredCounter("arb/transactionfeed/message/buildfailed", nil)

type MessageVersion uint32

const (
	MessageV2 MessageVersion = 2
)

// Consumers should ignore messages whose MessageKind they don't know.
type MessageKind string

const (
	MessageKindTransaction MessageKind = "Transaction"
	MessageKindRoundEnd    MessageKind = "RoundEnd"
)

// Envelope holds the fields every feed message starts with.
type Envelope struct {
	Version     MessageVersion `json:"version"`
	Kind        MessageKind    `json:"kind"`
	TimestampMs uint64         `json:"timestamp_ms"`
	PGARound    uint64         `json:"pga_round,omitzero"`
}

func newEnvelope(kind MessageKind, pgaRound uint64) Envelope {
	return Envelope{
		Version:     MessageV2,
		Kind:        kind,
		TimestampMs: arbmath.SaturatingUCast[uint64](time.Now().UnixMilli()),
		PGARound:    pgaRound,
	}
}

type TransactionFeedMessage struct {
	Envelope
	Transaction IncludedTransaction `json:"transaction"`
}

// RoundEndMessage marks the end of a group of transactions whose order was decided together.
// The group is a PGA round, or the whole block under other ordering modes, which omit pga_round.
// A group can be empty. The feed sends the group's transactions and its RoundEnd while the
// block is still being built, so a block attempt that fails or is retried repeats them under the
// same block_number. Consumers must treat every message as delivered at least once.
type RoundEndMessage struct {
	Envelope
	BlockNumber uint64 `json:"block_number"`
}

func BuildRoundEndMessage(blockNumber uint64, pgaRound uint64) *RoundEndMessage {
	return &RoundEndMessage{
		Envelope:    newEnvelope(MessageKindRoundEnd, pgaRound),
		BlockNumber: blockNumber,
	}
}

type IncludedTransaction struct {
	BlockNumber uint64            `json:"block_number"`
	TxIndex     uint32            `json:"tx_index"`
	RawTx       string            `json:"raw_tx"`
	TxHash      string            `json:"tx_hash"`
	Receipt     IncompleteReceipt `json:"receipt"`
}

type IncompleteReceipt struct {
	Status            uint8  `json:"status"`
	GasUsed           uint64 `json:"gas_used"`
	GasUsedForL1      uint64 `json:"gas_used_for_l1"`
	CumulativeGasUsed uint64 `json:"cumulative_gas_used"`
	EffectiveGasPrice string `json:"effective_gas_price"`
	BaseFee           string `json:"base_fee"`
	ContractAddress   string `json:"contract_address,omitempty"`
	Logs              []Log  `json:"logs"`
}

type Log struct {
	Address string   `json:"address"`
	Topics  []string `json:"topics"`
	Data    string   `json:"data"`
}

func BuildFeedMessage(header *types.Header, tx *types.Transaction, receipt *types.Receipt, pgaRound uint64) (*TransactionFeedMessage, error) {
	msg, err := buildFeedMessage(header, tx, receipt, pgaRound)
	if err != nil {
		messageBuildFailedCounter.Inc(1)
	}
	return msg, err
}

func buildFeedMessage(header *types.Header, tx *types.Transaction, receipt *types.Receipt, pgaRound uint64) (*TransactionFeedMessage, error) {
	if tx == nil {
		return nil, errors.New("nil transaction")
	}
	if header == nil {
		return nil, fmt.Errorf("nil header for tx %s", tx.Hash().Hex())
	}
	if header.BaseFee == nil {
		return nil, fmt.Errorf("header missing BaseFee for tx %s at block %s", tx.Hash().Hex(), header.Number)
	}
	if receipt == nil {
		return nil, fmt.Errorf("nil receipt for tx %s", tx.Hash().Hex())
	}
	// This field should have been populated by FillTransaction
	if receipt.EffectiveGasPrice == nil {
		return nil, fmt.Errorf("receipt missing EffectiveGasPrice for tx %s", tx.Hash().Hex())
	}

	rawTx, err := tx.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("MarshalBinary for tx %s: %w", tx.Hash().Hex(), err)
	}

	var contractAddress string
	if receipt.ContractAddress != (common.Address{}) {
		contractAddress = receipt.ContractAddress.Hex()
	}

	logs := make([]Log, len(receipt.Logs))
	for i, l := range receipt.Logs {
		topics := make([]string, len(l.Topics))
		for j, t := range l.Topics {
			topics[j] = t.Hex()
		}
		logs[i] = Log{
			Address: l.Address.Hex(),
			Topics:  topics,
			Data:    hexutil.Encode(l.Data),
		}
	}

	return &TransactionFeedMessage{
		Envelope: newEnvelope(MessageKindTransaction, pgaRound),
		Transaction: IncludedTransaction{
			BlockNumber: header.Number.Uint64(),
			TxIndex:     arbmath.SaturatingUUCast[uint32](receipt.TransactionIndex),
			RawTx:       hexutil.Encode(rawTx),
			TxHash:      tx.Hash().Hex(),
			Receipt: IncompleteReceipt{
				Status:            arbmath.SaturatingUUCast[uint8](receipt.Status),
				GasUsed:           receipt.GasUsed,
				CumulativeGasUsed: receipt.CumulativeGasUsed,
				EffectiveGasPrice: hexutil.EncodeBig(receipt.EffectiveGasPrice),
				GasUsedForL1:      receipt.GasUsedForL1,
				BaseFee:           hexutil.EncodeBig(header.BaseFee),
				ContractAddress:   contractAddress,
				Logs:              logs,
			},
		},
	}, nil
}
