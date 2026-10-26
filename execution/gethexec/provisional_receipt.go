// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos"
)

// marshalProvisionalReceipt renders the receipt of a transaction that has executed but whose
// block is not finished: the same fields eth_getTransactionReceipt returns, minus blockHash
// (at the top level and in each log), which does not exist yet, plus "provisional": true and
// the sequencer's own facts. The block can still fail afterwards.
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
			"topics":           l.Topics,
			"data":             hexutil.Bytes(l.Data),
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
		"effectiveGasPrice": (*hexutil.Big)(receipt.EffectiveGasPrice),
		"gasUsedForL1":      hexutil.Uint64(receipt.GasUsedForL1),
		"l1BlockNumber":     hexutil.Uint64(headerInfo.L1BlockNumber),
		"timeboosted":       exec.Timeboosted,
	}
	if len(receipt.PostState) > 0 && tx.Type() != types.ArbitrumLegacyTxType {
		fields["root"] = hexutil.Bytes(receipt.PostState)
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
