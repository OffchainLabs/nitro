// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package batching

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

var largeTxTests = []systest.Scenario{
	systest.Test(testRunBatchPosterLargeTx, systest.WithMultiNode(),
		systest.WithExecConfigOverride(func(c *gethexec.Config) { c.Sequencer.MaxTxDataSize = 110000 })),
}

func testRunBatchPosterLargeTx(env *systest.Env) {
	data := testhelpers.RandomSlice(100000)
	faucetAddr := env.L2.Info.GetAddress("Faucet")
	gas := env.L2.Info.TransferGas + 20000*uint64(len(data))
	tx := env.L2.Info.PrepareTxTo("Faucet", &faucetAddr, gas, common.Big0, data)
	env.L2.SendTx(tx)
	receiptA := env.L2.EnsureTxSucceeded(tx)
	receiptB := env.Follower().EnsureTxSucceeded(tx)
	env.Equal(receiptA.BlockHash, receiptB.BlockHash, "follower receipt block hash")
}
