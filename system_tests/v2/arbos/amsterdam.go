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
// floor and block header keep their pre-Amsterdam shape. EIP-7708 logs only
// EVM-level transfers, so ETH deposits stay log-free.
var amsterdamTests = []systest.Scenario{
	systest.Test(testRunArbOS70Rules, systest.WithArbOS(params.ArbosVersion_70)),
	systest.Test(testRunArbOS61To70Upgrade, systest.WithArbOS(params.ArbosVersion_61)),
	systest.Test(testRunArbOS70DepositHasNoTransferLog, systest.WithArbOS(params.ArbosVersion_70), systest.WithL1()),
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

	// EIP-7976 is off: zero calldata bytes cost the legacy per-byte gas.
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
