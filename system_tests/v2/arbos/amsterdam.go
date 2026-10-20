// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbos

import (
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// ArbOS 70 enables the Amsterdam EVM on Arbitrum: EIP-8024 opcodes, EIP-7708
// transfer logs and the EIP-7997 factory, while the intrinsic gas, calldata
// floor and block header keep their pre-Amsterdam shape. The chain owner can
// opt into the EIP-7976 calldata floor and EIP-7981 access list pricing.
// EIP-7708 logs only EVM-level transfers, so ETH deposits stay log-free.
var amsterdamTests = []systest.Scenario{
	systest.Test(testRunArbOS70Rules, systest.WithArbOS(params.ArbosVersion_70)),
	systest.Test(testRunArbOS61To70Upgrade, systest.WithArbOS(params.ArbosVersion_61)),
	systest.Test(testRunArbOS70DepositHasNoTransferLog, systest.WithArbOS(params.ArbosVersion_70), systest.WithL1()),
	systest.Test(testRunArbOS70CalldataPriceIncrease7976And7981, systest.WithArbOS(params.ArbosVersion_70)),
}

// EXCHANGE needs EIP-8024.
var exchangeCode = []byte{
	byte(vm.PUSH1), 1,
	byte(vm.PUSH1), 2,
	byte(vm.PUSH1), 3,
	byte(vm.EXCHANGE), 0x8e,
	byte(vm.POP),
	byte(vm.PUSH1), 0,
	byte(vm.MSTORE),
	byte(vm.PUSH1), 32,
	byte(vm.PUSH1), 0,
	byte(vm.RETURN),
}

func testRunArbOS70Rules(env *systest.Env) {
	env.Equal(params.DeterministicFactoryCode, env.L2.CodeAt(params.DeterministicFactoryAddress, nil), "EIP-7997 factory code")

	exchange := env.L2.DeployCode("Owner", exchangeCode)
	env.Equal(common.BigToHash(common.Big1).Bytes(), env.L2.CallContract(ethereum.CallMsg{To: &exchange}, nil), "EXCHANGE result")

	env.L2.Info.GenerateAccount("User")
	owner, user := env.L2.Info.GetAddress("Owner"), env.L2.Info.GetAddress("User")
	amount := big.NewInt(params.Ether)
	_, receipt := env.L2.TransferBalance("Owner", "User", amount)
	assertTransferLog(env, receipt, owner, user, amount)
	// EIP-2780 is off: a plain transfer costs the legacy base gas.
	env.Equal(params.TxGas, receipt.GasUsed-receipt.GasUsedForL1, "transfer L2 gas")

	// EIP-7976 is off by default: zero calldata bytes cost the legacy per-byte gas.
	data := make([]byte, 4000)
	gas := env.L2.EstimateGas(ethereum.CallMsg{From: owner, To: &user, Data: data})
	tx := env.L2.Info.PrepareTxTo("Owner", &user, gas+gas/5, nil, data)
	env.L2.SendTx(tx)
	receipt = env.L2.EnsureTxSucceeded(tx)
	env.Equal(params.TxGas+params.TxDataZeroGas*uint64(len(data)), receipt.GasUsed-receipt.GasUsedForL1, "calldata L2 gas")

	// EIP-7843 and EIP-7928 are off: headers carry neither field.
	for _, header := range []*types.Header{env.L2.HeaderByNumber(common.Big0), env.L2.HeaderByNumber(nil)} {
		env.True(header.SlotNumber == nil, "slotNumber set in header %v", header.Number)
		env.True(header.BlockAccessListHash == nil, "blockAccessListHash set in header %v", header.Number)
	}
}

func testRunArbOS61To70Upgrade(env *systest.Env) {
	exchange := env.L2.DeployCode("Owner", exchangeCode)
	_, err := env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{To: &exchange}, nil)
	env.ErrorContains(err, "invalid opcode", "EXCHANGE before the upgrade")
	env.Len(env.L2.CodeAt(params.DeterministicFactoryAddress, nil), 0, "EIP-7997 factory code before the upgrade")

	env.L2.Info.GenerateAccount("User")
	owner, user := env.L2.Info.GetAddress("Owner"), env.L2.Info.GetAddress("User")
	amount := big.NewInt(params.Ether)
	_, receipt := env.L2.TransferBalance("Owner", "User", amount)
	env.Len(receipt.Logs, 0, "transfer logs before the upgrade")

	upgradeArbOS(env, params.ArbosVersion_70)

	env.Equal(common.BigToHash(common.Big1).Bytes(), env.L2.CallContract(ethereum.CallMsg{To: &exchange}, nil), "EXCHANGE result after the upgrade")
	env.Equal(params.DeterministicFactoryCode, env.L2.CodeAt(params.DeterministicFactoryAddress, nil), "EIP-7997 factory code after the upgrade")
	_, receipt = env.L2.TransferBalance("Owner", "User", amount)
	assertTransferLog(env, receipt, owner, user, amount)
}

func testRunArbOS70DepositHasNoTransferLog(env *systest.Env) {
	txOpts := env.L1.TransactOpts("User")
	txOpts.Value = big.NewInt(13)
	oldBalance := env.L2.BalanceAt(txOpts.From)

	l1tx, err := env.L1.DelayedInbox().DepositEth439370b1(&txOpts)
	env.Require(err, "DepositEth")
	l1Receipt := env.L1.EnsureTxSucceeded(l1tx)

	env.L1.WaitForDelayBlocks()
	l2tx := env.LookupL2Tx(l1Receipt)
	receipt := env.L2.EnsureTxSucceeded(l2tx)

	// The bridge aliases the sender while the EOA recipient stays un-aliased,
	// so this deposit moves value between two different accounts.
	deposit, ok := l2tx.GetInner().(*types.ArbitrumDepositTx)
	env.True(ok, "L2 tx type %T", l2tx.GetInner())
	env.Equal(txOpts.From, deposit.To, "deposit recipient")
	env.True(deposit.From != deposit.To, "deposit sender equals recipient")

	env.Len(receipt.Logs, 0, "deposit logs")
	newBalance := env.L2.BalanceAtBlock(txOpts.From, receipt.BlockNumber)
	env.EqualBig(txOpts.Value, new(big.Int).Sub(newBalance, oldBalance), "deposited amount")
}

// The owner toggle applies the EIP-7976 floor and the EIP-7981 access list
// pricing on top of the EIP-7623 floor, which the owner enables separately.
func testRunArbOS70CalldataPriceIncrease7976And7981(env *systest.Env) {
	callOpts := &bind.CallOpts{Context: env.Ctx}
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	arbOwnerPublic, err := precompilesgen.NewArbOwnerPublic(types.ArbOwnerPublicAddress, env.L2.Client)
	env.Require(err)
	ownerAuth := env.L2.TransactOpts("Owner")

	enabled, err := arbOwnerPublic.IsCalldataPriceIncrease7976And7981Enabled(callOpts)
	env.Require(err)
	env.True(!enabled, "EIP-7976 pricing enabled by default")

	// The EIP-7976 pricing applies on top of the EIP-7623 floor, so enabling
	// it first is rejected. The explicit gas limit skips estimation so the
	// revert happens on chain.
	noEstimateAuth := ownerAuth
	noEstimateAuth.GasLimit = 1_000_000
	tx, err := arbOwner.SetCalldataPriceIncrease7976And7981(&noEstimateAuth, true)
	env.Require(err)
	env.L2.EnsureTxFailed(tx)
	enabled, err = arbOwnerPublic.IsCalldataPriceIncrease7976And7981Enabled(callOpts)
	env.Require(err)
	env.True(!enabled, "EIP-7976 pricing enabled without EIP-7623")

	// The poster cost would otherwise lift every transaction above the floor.
	tx, err = arbOwner.SetL1PricePerUnit(&ownerAuth, common.Big0)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	tx, err = arbOwner.SetCalldataPriceIncrease(&ownerAuth, true)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)

	env.L2.Info.GenerateAccount("User")
	owner, user := env.L2.Info.GetAddress("Owner"), env.L2.Info.GetAddress("User")
	data := make([]byte, 4000)
	sendCalldata := func() *types.Receipt {
		gas := env.L2.EstimateGas(ethereum.CallMsg{From: owner, To: &user, Data: data})
		tx := env.L2.Info.PrepareTxTo("Owner", &user, gas, nil, data)
		env.L2.SendTx(tx)
		return env.L2.EnsureTxSucceeded(tx)
	}
	receipt := sendCalldata()
	env.Equal(params.TxGas+params.TxCostFloorPerToken*uint64(len(data)), receipt.GasUsed, "EIP-7623 floor gas")

	tx, err = arbOwner.SetCalldataPriceIncrease7976And7981(&ownerAuth, true)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	enabled, err = arbOwnerPublic.IsCalldataPriceIncrease7976And7981Enabled(callOpts)
	env.Require(err)
	env.True(enabled, "EIP-7976 pricing enabled by the owner")

	receipt = sendCalldata()
	env.Equal(params.TxGas+params.TxTokenPerNonZeroByte*params.TxCostFloorPerToken7976*uint64(len(data)), receipt.GasUsed, "EIP-7976 floor gas")

	// EIP-7981 prices access list entries as calldata in the intrinsic gas,
	// which exceeds the floor for a transaction with no calldata.
	accessList := types.AccessList{{Address: user, StorageKeys: []common.Hash{common.HexToHash("0xaa")}}}
	ownerInfo := env.L2.Info.GetInfoWithPrivKey("Owner")
	sendAccessList := func() *types.Receipt {
		gas := env.L2.EstimateGas(ethereum.CallMsg{From: owner, To: &user, AccessList: accessList})
		tx := env.L2.Info.SignTxAs("Owner", &types.DynamicFeeTx{
			To:         &user,
			Gas:        gas,
			GasTipCap:  env.L2.Info.GasPrice,
			GasFeeCap:  env.L2.Info.GasPrice,
			Nonce:      ownerInfo.Nonce.Add(1) - 1,
			AccessList: accessList,
		})
		env.L2.SendTx(tx)
		return env.L2.EnsureTxSucceeded(tx)
	}
	receipt = sendAccessList()
	legacyAccessListGas := params.TxAccessListAddressGas + params.TxAccessListStorageKeyGas
	accessListGas := legacyAccessListGas +
		(common.AddressLength+common.HashLength)*params.TxTokenPerNonZeroByte*params.TxCostFloorPerToken7976
	env.Equal(params.TxGas+accessListGas, receipt.GasUsed, "EIP-7981 access list gas")

	// Disabling EIP-7623 turns the floor off in every form, so the EIP-7976
	// bit is cleared with it and pricing returns to the legacy schedule.
	tx, err = arbOwner.SetCalldataPriceIncrease(&ownerAuth, false)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	enabled, err = arbOwnerPublic.IsCalldataPriceIncrease7976And7981Enabled(callOpts)
	env.Require(err)
	env.True(!enabled, "EIP-7976 pricing enabled after disabling EIP-7623")
	receipt = sendCalldata()
	env.Equal(params.TxGas+params.TxDataZeroGas*uint64(len(data)), receipt.GasUsed, "legacy calldata gas")
	receipt = sendAccessList()
	env.Equal(params.TxGas+legacyAccessListGas, receipt.GasUsed, "legacy access list gas")
}

// upgradeArbOS schedules an immediate upgrade to version, sends a tx so a
// block applies it, and checks the version ArbSys reports.
func upgradeArbOS(env *systest.Env, version uint64) {
	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.TransactOpts("Owner")
	tx, err := arbOwner.ScheduleArbOSUpgrade(&auth, version, 0)
	env.Require(err)
	env.L2.EnsureTxSucceeded(tx)
	env.L2.TransferBalance("Owner", "Owner", common.Big1)

	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, env.L2.Client)
	env.Require(err)
	got, err := arbSys.ArbOSVersion(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	// ArbSys reports the version offset by 55.
	env.EqualBig(new(big.Int).SetUint64(55+version), got, "ArbOS version after the upgrade")
}

// assertTransferLog checks that receipt carries exactly the EIP-7708 log for
// a transfer of amount from `from` to `to`.
func assertTransferLog(env *systest.Env, receipt *types.Receipt, from, to common.Address, amount *big.Int) {
	env.Len(receipt.Logs, 1, "transfer logs")
	log := receipt.Logs[0]
	env.Equal(params.SystemAddress, log.Address, "transfer log address")
	env.Equal([]common.Hash{params.EthTransferLogEvent, common.BytesToHash(from.Bytes()), common.BytesToHash(to.Bytes())}, log.Topics, "transfer log topics")
	env.Equal(common.BigToHash(amount).Bytes(), log.Data, "transfer log data")
}
