// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package staking

import (
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/solgen/go/contractsgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/solgen/go/rollupgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var fastConfirmTests = []systest.Scenario{
	systest.Test(testRunFastConfirmation, systest.WithStakingValidation(), systest.WithFastConfirmation()),
	systest.Test(testRunFastConfirmationWithdrawal, systest.WithStakingValidation(), systest.WithFastConfirmation()),
	systest.Test(testRunSafeFastConfirmation, systest.WithStakingValidation(), systest.WithSafeFastConfirmation()),
	systest.Test(testRunSafeFastConfirmationWithoutQuorum, systest.WithStakingValidation(), systest.WithSafeFastConfirmationWithoutQuorum()),
}

// testRunFastConfirmation asserts that the staker confirms an assertion through
// the fast-confirmation path. The rollup's confirmation period is far out of
// reach here. Nothing else could have moved the confirmed assertion.
func testRunFastConfirmation(env *systest.Env) {
	stopBackgroundTxs := startBackgroundTxs(env)
	defer stopBackgroundTxs()

	rollup := bindRollup(env)
	genesis := latestConfirmed(env, rollup)
	env.WaitForL1State("an assertion to be fast-confirmed", func() bool {
		return latestConfirmed(env, rollup) != genesis
	})
}

// testRunFastConfirmationWithdrawal asserts that an outbox message executes once
// fast confirmation has confirmed the assertion holding it, and that both the
// receiver's and the sender's balances move by the withdrawn amount.
func testRunFastConfirmationWithdrawal(env *systest.Env) {
	stopBackgroundTxs := startBackgroundTxs(env)
	defer stopBackgroundTxs()

	depositEth(env, big.NewInt(params.Ether))

	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, env.L2.Client)
	env.Require(err, "NewArbSys")

	env.L1.Info.GenerateAccount("Receiver")
	receiver := env.L1.Info.GetAddress("Receiver")
	sender := env.L2.Info.GetAddress("Owner")
	senderBefore := env.L2.BalanceAt(sender)
	withdrawAmount := big.NewInt(1000)

	auth := env.L2.TransactOpts("Owner")
	auth.Value = withdrawAmount
	tx, err := arbSys.WithdrawEth(&auth, receiver)
	env.Require(err, "WithdrawEth")
	receipt := env.L2.EnsureTxSucceeded(tx)

	executeWithdrawalWhenConfirmed(env, receipt)

	env.EqualBig(withdrawAmount, env.L1.BalanceAt(receiver), "receiver balance on L1")
	gasSpent := new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasUsed), receipt.EffectiveGasPrice)
	spent := new(big.Int).Add(withdrawAmount, gasSpent)
	env.EqualBig(new(big.Int).Sub(senderBefore, spent), env.L2.BalanceAt(sender), "sender balance on L2")
}

// bindRollup binds the rollup the staking follower posts assertions to.
func bindRollup(env *systest.Env) *rollupgen.RollupUserLogic {
	rollup, err := rollupgen.NewRollupUserLogic(env.L2.Consensus.DeployInfo.Rollup, env.L1.Client)
	env.Require(err, "NewRollupUserLogic")
	return rollup
}

// latestConfirmed reads the confirmed assertion's hash. BOLD identifies an
// assertion by hash rather than by number, leaving change the only comparison.
func latestConfirmed(env *systest.Env, rollup *rollupgen.RollupUserLogic) [32]byte {
	hash, err := rollup.LatestConfirmed(&bind.CallOpts{Context: env.Ctx})
	env.Require(err, "LatestConfirmed")
	return hash
}

// testRunSafeFastConfirmation asserts that two stakers sharing a Safe confirm an
// assertion through it, each having approved. The rollup's confirmation period
// is out of reach, leaving the Safe the only route to a confirmed assertion.
func testRunSafeFastConfirmation(env *systest.Env) {
	stopBackgroundTxs := startBackgroundTxs(env)
	defer stopBackgroundTxs()

	rollup := bindRollup(env)
	genesis := latestConfirmed(env, rollup)
	env.WaitForL1State("the Safe to fast-confirm an assertion", func() bool {
		return latestConfirmed(env, rollup) != genesis
	})

	for _, owner := range []string{"Validator", "Validator2"} {
		env.True(safeApprovedBy(env, env.L1.Info.GetAddress(owner)),
			"confirmation happened without %s approving", owner)
	}
}

// testRunSafeFastConfirmationWithoutQuorum asserts that one owner's approval
// leaves the assertion unconfirmed. Only the first staker runs. The Safe's
// threshold is unreachable rather than just slow.
func testRunSafeFastConfirmationWithoutQuorum(env *systest.Env) {
	stopBackgroundTxs := startBackgroundTxs(env)
	defer stopBackgroundTxs()

	rollup := bindRollup(env)
	genesis := latestConfirmed(env, rollup)
	env.WaitForL1State("the sole staker to approve a fast confirmation", func() bool {
		return safeApprovedBy(env, env.L1.Info.GetAddress("Validator"))
	})

	env.L1.AdvanceBlocks(quorumHoldBlocks)
	env.Equal(genesis, latestConfirmed(env, rollup), "one owner's approval confirmed an assertion")
}

// quorumHoldBlocks is how far the parent chain moves while the without-quorum
// scenario watches for a confirmation that must not arrive.
const quorumHoldBlocks = 10

// safeApprovedBy reports whether owner has approved any fast-confirmation hash
// on the rollup's Safe.
func safeApprovedBy(env *systest.Env, owner common.Address) bool {
	safe, err := contractsgen.NewSafeFilterer(env.L1.Info.GetAddress("FastConfirmSafe"), env.L1.Client)
	env.Require(err, "NewSafeFilterer")
	it, err := safe.FilterApproveHash(&bind.FilterOpts{Context: env.Ctx}, nil, []common.Address{owner})
	env.Require(err, "FilterApproveHash")
	defer it.Close()
	found := it.Next()
	env.Require(it.Error(), "ApproveHash logs")
	return found
}
