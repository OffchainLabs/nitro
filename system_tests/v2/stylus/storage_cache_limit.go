// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var storageCacheLimitTests = []systest.Scenario{
	systest.Test(testRunStylusStorageCacheLimit,
		systest.MinArbOS(params.ArbosVersion_Stylus),
		systest.WithExecConfigOverride(func(c *gethexec.Config) {
			c.StylusTarget.MaxStorageCacheSlots = 1
		}),
	),
}

// testRunStylusStorageCacheLimit asserts that a call caching more storage slots than
// --execution.stylus-target.max-storage-cache-slots fails under eth_call and is refused by
// the sequencer, while a callee reverting with the limit's message stays an ordinary revert.
func testRunStylusStorageCacheLimit(env *systest.Env) {
	multicall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))

	revertMessage := []byte(programs.ErrStorageCacheLimitExceeded.Error())
	revertCode := program.New().Mstore(revertMessage, 0).Push(len(revertMessage)).Push(0).Op(vm.REVERT).Bytes()
	reverter := env.L2.DeployCode("Owner", revertCode)
	revertArgs := multicallAppend(multicallEmptyArgs(), vm.CALL, reverter, nil)

	_, err := env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &multicall, Gas: 1e9, Data: revertArgs}, nil)
	env.ErrorContains(err, "execution reverted")

	revertTx := env.L2.Info.PrepareTxTo("Owner", &multicall, 1e9, nil, revertArgs)
	env.L2.SendTx(revertTx)
	env.L2.EnsureTxFailed(revertTx)

	storeArgs := multicallEmptyArgs()
	storeArgs = multicallAppendStore(storeArgs, common.HexToHash("0x01"), common.HexToHash("0x11"), false, true)
	storeArgs = multicallAppendStore(storeArgs, common.HexToHash("0x02"), common.HexToHash("0x22"), false, true)

	_, err = env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &multicall, Gas: 1e9, Data: storeArgs}, nil)
	env.ErrorContains(err, programs.ErrStorageCacheLimitExceeded.Error())

	// A refused tx still takes a nonce from the local counter, so it comes from
	// an account nothing else sends from.
	env.L2.Info.GenerateAccount("Refused")
	limitTx := env.L2.Info.PrepareTxTo("Refused", &multicall, 1e9, nil, storeArgs)
	env.L2.TransferBalance("Faucet", "Refused", limitTx.Cost())
	env.ErrorContains(env.L2.Client.SendTransaction(env.Ctx, limitTx), state.ErrSeqFilter.Error())
}
