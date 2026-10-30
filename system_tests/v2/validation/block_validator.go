// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package validation

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	testflag "github.com/offchainlabs/nitro/util/testhelpers/flag"
	"github.com/offchainlabs/nitro/validator/server_api"
)

func init() {
	systest.Test(testRunBlockValidatorSimple, systest.WithL1(), systest.WithSequencer(systest.Validates()), systest.MatrixValidatorKind(systest.ValidatorJIT, systest.ValidatorArbitrator))
	systest.Test(testRunStakingValidation, systest.WithFollower(systest.Stakes()))
	systest.Test(testRunFollowerValidates, systest.WithL1(), systest.WithFollower(systest.Validates()))
	systest.Test(testRunValidatesOnRequest, systest.WithSequencer(systest.ValidatesOnRequest()))
	systest.Test(testRunFollowerValidatesOnRequest, systest.WithFollower(systest.ValidatesOnRequest()))
	systest.Test(testRunRecordBlockInputs, systest.WithSequencer(systest.ValidatesOnRequest()), systest.WithExclusive())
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
	env.True(env.L2.Consensus().BlockValidator == nil, "sequencer runs a block validator")
	env.L2.Info.GenerateAccount("User2")
	_, receipt := env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	pos := arbutil.MessageIndex(receipt.BlockNumber.Uint64())

	env.L2.ValidateMessage(pos)
	inputs := env.L2.ValidationInputsAt(pos)
	env.NotNil(inputs.ExpectedEndState, "expected end state")
	env.Equal(receipt.BlockHash, inputs.ExpectedEndState.BlockHash, "end state block hash")
}

func testRunRecordBlockInputs(env *systest.Env) {
	env.L2.Info.GenerateAccount("User2")
	_, receipt := env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
	block := receipt.BlockNumber.Uint64()
	dir := env.TempDir()
	defer setFlag(testflag.RecordBlockInputsWithBaseDir, dir)()
	defer setFlag(testflag.RecordBlockInputsWithSlug, "")()
	defer setFlag(testflag.RecordBlockInputsWithTimestampDirEnabled, false)()
	defer setFlag(testflag.RecordBlockInputsWithBlockIdInFileNameEnabled, true)()
	defer setFlag(testflag.RecordBlockInputsEnable, false)()

	env.L2.RecordBlockInputs(block)
	entries, err := os.ReadDir(dir)
	env.Require(err)
	env.Empty(entries, "files written with --recordBlockInputs.enable unset")

	*testflag.RecordBlockInputsEnable = true
	env.L2.RecordBlockInputs(block)
	var files []string
	env.Require(filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, path)
		}
		return err
	}))
	env.Len(files, 1, "recorded files")
	pos, err := arbutil.BlockNumberToMessageIndex(block, env.ChainConfig().ArbitrumChainParams.GenesisBlockNum)
	env.Require(err)
	rel, err := filepath.Rel(dir, files[0])
	env.Require(err)
	env.Equal(fmt.Sprintf("block_inputs_%d.json", pos), filepath.Base(rel), "recorded file name")
	runDir := filepath.Dir(rel)
	env.True(strings.Contains(runDir, "_RecordBlockInputs") && !strings.ContainsRune(runDir, filepath.Separator), "recorded file %s, want it one level under the run name", rel)
	data, err := os.ReadFile(files[0])
	env.Require(err)
	var recorded server_api.InputJSON
	env.Require(json.Unmarshal(data, &recorded))
	env.Equal(uint64(pos), recorded.Id, "recorded message")
	want := []rawdb.WasmTarget{rawdb.TargetWavm, rawdb.TargetWasm, rawdb.LocalTarget()}
	slices.Sort(want)
	env.Equal(want, slices.Sorted(maps.Keys(recorded.UserWasms)), "recorded targets")

	env.L2.RecordBlockInputs(block, rawdb.LocalTarget())
	data, err = os.ReadFile(files[0])
	env.Require(err)
	recorded = server_api.InputJSON{}
	env.Require(json.Unmarshal(data, &recorded))
	env.Equal([]rawdb.WasmTarget{rawdb.LocalTarget()}, slices.Sorted(maps.Keys(recorded.UserWasms)), "recorded targets when given")
}

// setFlag sets a process-wide test flag and returns its restore. Only a WithExclusive scenario
// calls it, so no concurrent scenario reads the flag meanwhile.
func setFlag[T any](flag *T, value T) func() {
	old := *flag
	*flag = value
	return func() { *flag = old }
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
	env.Equal([]common.Hash{common.HexToHash(systest.PublishedRelease().Machine)}, env.Follower().Consensus().BlockValidator.GetModuleRootsToValidate(), "validated module roots")
}

func testRunFollowerValidates(env *systest.Env) {
	env.True(env.L2.Consensus().BlockValidator == nil, "sequencer runs a block validator")
	env.NotNil(env.Follower().Consensus().BlockValidator, "follower block validator")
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
