// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func init() {
	systest.Test(testRunRetryableFilteringStylusSandwichRollback, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableFilteringStylusGroupRollbackNoCacheLeak, withFilteredDelayedSequencing)
	systest.Test(testRunRetryableFilteringStylusDelayedSandwichRollback, withFilteredDelayedSequencing)
}

// The sandwich scenarios write slotBefore and slotAfter around a filtered
// redeem that writes slotRedeem, all in the multicall program's storage.
var (
	slotBefore = common.HexToHash("0x01")
	slotRedeem = common.HexToHash("0x02")
	slotAfter  = common.HexToHash("0x03")
	slotValue  = common.HexToHash("0xaa")
)

func storeSlot(slot common.Hash) []byte {
	return systest.MulticallAppendStore(systest.MulticallEmptyArgs(), slot, slotValue, false, false)
}

// setupRetryableStylus sets up retryable filtering, then deploys the multicall
// program a retryable calls and a storage program for the scenario to filter.
func setupRetryableStylus(env *systest.Env) (multicall, filtered, beneficiary common.Address) {
	setupRetryableFiltering(env)
	beneficiary = cleanBeneficiary(env)
	multicall = env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	filtered = env.L2.DeployWasm("Owner", systest.RustProgram("storage"))
	return multicall, filtered, beneficiary
}

// testRunRetryableFilteringStylusSandwichRollback requires a filtered redeem's group
// rollback to keep the writes of the txs around it in the same block.
func testRunRetryableFilteringStylusSandwichRollback(env *systest.Env) {
	multicall, filtered, beneficiary := setupRetryableStylus(env)
	retry := systest.MulticallAppend(storeSlot(slotRedeem), vm.CALL, filtered, systest.MulticallEmptyArgs())
	ticketId := submitRetryableWithoutAutoRedeem(env, multicall, common.Big0, beneficiary, retry)
	env.L2.SetFilteredAddresses(filtered)

	_, errs := env.L2.SequenceInOneBlock(
		senderTx(env, "Sender1", multicall, storeSlot(slotBefore)),
		senderTx(env, "Redeemer", types.ArbRetryableTxAddress, packRedeem(env, ticketId)),
		senderTx(env, "Sender2", multicall, storeSlot(slotAfter)),
	)
	env.Require(errs[0], "the write before the redeem")
	env.ErrorContains(errs[1], "cascading redeem filtered", "the redeem")
	env.Require(errs[2], "the write after the redeem")

	env.L2.RequireStorageAt(multicall, slotBefore, slotValue)
	env.L2.RequireStorageAt(multicall, slotRedeem, common.Hash{})
	env.L2.RequireStorageAt(multicall, slotAfter, slotValue)
}

// testRunRetryableFilteringStylusGroupRollbackNoCacheLeak requires a filtered redeem's group
// rollback to undo its user tx's warm-up of the program, so later txs in the block find it cold.
func testRunRetryableFilteringStylusGroupRollbackNoCacheLeak(env *systest.Env) {
	multicall, filtered, beneficiary := setupRetryableStylus(env)
	retry := systest.MulticallAppend(systest.MulticallEmptyArgs(), vm.CALL, filtered, systest.MulticallEmptyArgs())
	ticketId := submitRetryableWithoutAutoRedeem(env, multicall, common.Big0, beneficiary, retry)
	env.L2.SetFilteredAddresses(filtered)

	// The redeem goes through multicall, so the user tx warms the program before its retry is filtered.
	redeem := senderTx(env, "Redeemer", multicall, systest.MulticallAppend(systest.MulticallEmptyArgs(), vm.CALL, types.ArbRetryableTxAddress, packRedeem(env, ticketId)))
	txB := senderTx(env, "SenderB", multicall, systest.MulticallEmptyArgs())
	txC := senderTx(env, "SenderC", multicall, systest.MulticallEmptyArgs())
	block, errs := env.L2.SequenceInOneBlock(redeem, txB, txC)
	env.ErrorContains(errs[0], "cascading redeem filtered", "the redeem")
	env.Require(errs[1], "txB")
	env.Require(errs[2], "txC")

	requireStylusInitGasDelta(env, block, txB, txC, programInitDiscount(env, multicall))
}

// testRunRetryableFilteringStylusDelayedSandwichRollback halts the delayed sequencer on the
// middle of three auto-redeems and requires only the outer two to write, the first before the halt.
func testRunRetryableFilteringStylusDelayedSandwichRollback(env *systest.Env) {
	multicall, filtered, beneficiary := setupRetryableStylus(env)
	env.L2.SetFilteredAddresses(filtered)

	submit := func(retry []byte) common.Hash {
		return submitRetryable(env, "Faucet", multicall, common.Big0, beneficiary, beneficiary, retry, autoRedeemGas)
	}
	ticketBefore := submit(storeSlot(slotBefore))
	ticketFiltered := submit(systest.MulticallAppend(storeSlot(slotRedeem), vm.CALL, filtered, systest.MulticallEmptyArgs()))
	ticketAfter := submit(storeSlot(slotAfter))
	env.L1.WaitForDelayBlocks()

	env.L2.WaitForDelayedSequencerHalt([]common.Hash{ticketFiltered})
	env.L2.WaitForReceipt(ticketBefore)
	env.L2.RequireStorageAt(multicall, slotBefore, slotValue)
	env.L2.RequireStorageAt(multicall, slotRedeem, common.Hash{})
	env.L2.RequireStorageAt(multicall, slotAfter, common.Hash{})

	bypassHalt(env, ticketFiltered)
	env.L2.WaitForReceipt(ticketAfter)
	env.L2.RequireStorageAt(multicall, slotRedeem, common.Hash{})
	env.L2.RequireStorageAt(multicall, slotAfter, slotValue)
}
