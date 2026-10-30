// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package validation

import (
	"math/big"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func init() {
	systest.Test(testRunBlockValidatorSimple, systest.WithL1(), systest.WithSequencer(systest.Validates()), systest.MatrixValidatorKind(systest.ValidatorJIT, systest.ValidatorArbitrator))
	systest.Test(testRunStakingValidation, systest.WithFollower(systest.Stakes()))
	systest.Test(testRunFollowerValidates, systest.WithL1(), systest.WithFollower(systest.Validates()))
	systest.Test(testRunValidatesOnRequest, systest.WithSequencer(systest.ValidatesOnRequest()))
	systest.Test(testRunFollowerValidatesOnRequest, systest.WithFollower(systest.ValidatesOnRequest()))
	systest.Test(testRunBlockValidatorDA, systest.WithFollower(systest.Validates()),
		systest.MatrixDA(systest.DAAnyTrust, systest.DAReferenceDA), systest.MatrixValidatorKind(systest.ValidatorJIT, systest.ValidatorArbitrator))
	systest.Test(testRunBlockValidatorEthSend, systest.Named("BlockValidatorPublishedMachine"), systest.WithL1(), systest.WithFollower(systest.Validates()),
		systest.WithPublishedMachine(), systest.MatrixValidatorKind(systest.ValidatorJIT, systest.ValidatorArbitrator))
}

func testRunFollowerValidatesOnRequest(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	_, receipt := env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	env.WaitForFollowersSync()
	env.Follower().ValidateMessage(arbutil.MessageIndex(receipt.BlockNumber.Uint64()))
}

func testRunValidatesOnRequest(env *systest.Env) {
	env.True(env.L2.Internals().Consensus.BlockValidator == nil, "sequencer runs a block validator")
	env.L2.Info.GenerateAccount("User2")
	_, receipt := env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	pos := arbutil.MessageIndex(receipt.BlockNumber.Uint64())

	env.L2.ValidateMessage(pos)
	inputs := env.L2.ValidationInputsAt(pos)
	env.NotNil(inputs.ExpectedEndState, "expected end state")
	env.Equal(receipt.BlockHash, inputs.ExpectedEndState.BlockHash, "end state block hash")
}

func testRunBlockValidatorDA(env *systest.Env) {
	perTransfer := big.NewInt(1e12)
	env.L2.Info.GenerateAccount("User2")
	env.L2.TransferBalance("Owner", "User2", perTransfer)
	env.SendSignedTxViaL1(env.L2.Info.PrepareTx("Owner", "User2", 30002, perTransfer, nil))
	env.WaitForFollowersSync()
	env.EqualBig(new(big.Int).Mul(perTransfer, big.NewInt(2)), env.Follower().BalanceAt(env.L2.Info.GetAddress("User2")), "follower balance")
}

func testRunBlockValidatorEthSend(env *systest.Env) {
	perTransfer := big.NewInt(1e12)
	env.L2.Info.GenerateAccount("User2")
	env.L2.TransferBalance("Owner", "User2", perTransfer)
	env.SendSignedTxViaL1(env.L2.Info.PrepareTx("Owner", "User2", 30002, perTransfer, nil))
	env.WaitForFollowersSync()
	env.EqualBig(new(big.Int).Mul(perTransfer, big.NewInt(2)), env.Follower().BalanceAt(env.L2.Info.GetAddress("User2")), "follower balance")
	env.Equal([]common.Hash{common.HexToHash(systest.PublishedRelease().Machine)}, env.Follower().Internals().Consensus.BlockValidator.GetModuleRootsToValidate(), "validated module roots")
}

func testRunFollowerValidates(env *systest.Env) {
	env.True(env.L2.Internals().Consensus.BlockValidator == nil, "sequencer runs a block validator")
	env.NotNil(env.Follower().Internals().Consensus.BlockValidator, "follower block validator")
	env.L2.Info.GenerateAccount("User2")
	env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	env.WaitForFollowersSync()
	env.Follower().WaitForValidation()
}

func testRunBlockValidatorSimple(env *systest.Env) {
	contractCode := program.New().
		Op(vm.PUSH0, vm.PUSH0).
		Push(8). // the prelude length
		Op(vm.PUSH0, vm.CODECOPY, vm.PUSH0, vm.BLOBHASH, vm.RETURN).
		Bytes()
	for range 8 {
		gas := env.L2.EstimateGas(ethereum.CallMsg{
			From:  env.L2.Info.GetAddress("Owner"),
			Value: common.Big0,
			Data:  contractCode,
		})
		tx := env.L2.Info.PrepareTxTo("Owner", nil, gas, common.Big0, contractCode)
		env.L2.Send(tx)
	}

	env.L2.Info.GenerateAccount("User2")
	delayedTx := env.L2.Info.PrepareTx("Owner", "User2", 30002, big.NewInt(1e12), nil)
	env.SendSignedTxViaL1(delayedTx)
}

func testRunStakingValidation(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	txs := []*types.Transaction{
		env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, big.NewInt(1e12), nil),
		env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, big.NewInt(1e12), nil),
	}
	env.L2.SendAll(txs)

	env.WaitForFollowersSync()
	bal := env.Follower().BalanceAt(env.L2.Info.GetAddress("User2"))
	env.EqualBig(big.NewInt(2e12), bal, "follower balance")
}
