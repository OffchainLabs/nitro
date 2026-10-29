// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"bytes"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos"
)

// marshalProvisionalReceipt renders the receipt of a transaction that has executed but whose
// block is not finished: the same fields eth_getTransactionReceipt returns, with an all-zero
// blockHash (at the top level and in each log), since the real one does not exist yet, plus
// "provisional": true and the sequencer's own facts. The block can still fail afterwards. The
// block builder keeps modifying the live receipt and header until the block is done, so the
// map copies every slice and big.Int it embeds and shares no mutable memory with them.
func marshalProvisionalReceipt(exec *arbos.TxExecution, chainConfig *params.ChainConfig) map[string]interface{} {
	tx, receipt, header := exec.Tx, exec.Receipt, exec.Header
	headerInfo := types.DeserializeHeaderExtraInformation(header)
	signer := types.MakeSigner(chainConfig, header.Number, header.Time, headerInfo.ArbOSFormatVersion)
	from, _ := types.Sender(signer, tx)
	txIndex := hexutil.Uint64(receipt.TransactionIndex)

	logs := make([]map[string]interface{}, 0, len(receipt.Logs))
	for _, l := range receipt.Logs {
		if l == nil {
			continue
		}
		logs = append(logs, map[string]interface{}{
			"address":          l.Address,
			"topics":           slices.Clone(l.Topics),
			"data":             hexutil.Bytes(bytes.Clone(l.Data)),
			"blockHash":        common.Hash{},
			"blockNumber":      hexutil.Uint64(l.BlockNumber),
			"blockTimestamp":   hexutil.Uint64(l.BlockTimestamp),
			"transactionHash":  tx.Hash(),
			"transactionIndex": txIndex,
			"logIndex":         hexutil.Uint64(l.Index),
			"removed":          false,
		})
	}

	fields := map[string]interface{}{
		"provisional":       true,
		"blockHash":         common.Hash{},
		"blockNumber":       hexutil.Uint64(header.Number.Uint64()),
		"transactionHash":   tx.Hash(),
		"transactionIndex":  txIndex,
		"from":              from,
		"to":                tx.To(),
		"gasUsed":           hexutil.Uint64(receipt.GasUsed),
		"cumulativeGasUsed": hexutil.Uint64(receipt.CumulativeGasUsed),
		"contractAddress":   nil,
		"logs":              logs,
		"logsBloom":         receipt.Bloom,
		"type":              hexutil.Uint(tx.Type()),
		"effectiveGasPrice": (*hexutil.Big)(cloneBig(receipt.EffectiveGasPrice)),
		"gasUsedForL1":      hexutil.Uint64(receipt.GasUsedForL1),
		"l1BlockNumber":     hexutil.Uint64(headerInfo.L1BlockNumber),
		"timeboosted":       exec.Timeboosted,
	}
	if len(receipt.PostState) > 0 && tx.Type() != types.ArbitrumLegacyTxType {
		fields["root"] = hexutil.Bytes(bytes.Clone(receipt.PostState))
	} else {
		fields["status"] = hexutil.Uint(receipt.Status)
	}
	if receipt.ContractAddress != (common.Address{}) {
		fields["contractAddress"] = receipt.ContractAddress
	}
	if exec.PGARound != 0 {
		fields["pgaRound"] = hexutil.Uint64(exec.PGARound)
	}
	return fields
}

func cloneBig(b *big.Int) *big.Int {
	if b == nil {
		return nil
	}
	return new(big.Int).Set(b)
}
