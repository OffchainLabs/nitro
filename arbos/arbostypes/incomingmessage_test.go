// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbostypes

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
)

// The legacy inbox-tracker read and the validator parse batch posting reports
// without a fetcher and fill the gas fields later, if at all.
func TestParseBatchPostingReportWithoutBatchFetcher(t *testing.T) {
	var report []byte
	report = append(report, common.BigToHash(big.NewInt(0x5555)).Bytes()...) // batch timestamp
	report = append(report, common.HexToAddress("0x6666").Bytes()...)        // batch poster
	report = append(report, common.HexToHash("0x1234").Bytes()...)           // data hash
	report = append(report, common.BigToHash(big.NewInt(3)).Bytes()...)      // batch number
	report = append(report, common.BigToHash(big.NewInt(0x7777)).Bytes()...) // base fee estimate
	requestId := common.BigToHash(big.NewInt(7))
	msg := &L1IncomingMessage{
		Header: &L1IncomingMessageHeader{
			Kind:        L1MessageType_BatchPostingReport,
			Poster:      common.HexToAddress("0x1111"),
			BlockNumber: 0x2222,
			Timestamp:   0x3333,
			RequestId:   &requestId,
			L1BaseFee:   big.NewInt(0x4444),
		},
		L2msg: report,
	}
	serialized, err := msg.Serialize()
	require.NoError(t, err)

	parsed, err := ParseIncomingL1Message(bytes.NewReader(serialized), nil)
	require.NoError(t, err)
	require.Nil(t, parsed.BatchDataStats)
	require.Nil(t, parsed.LegacyBatchGasCost)
}
