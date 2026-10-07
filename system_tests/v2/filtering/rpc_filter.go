// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"bytes"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
)

var withETHCallFilter = systest.Compose(
	systest.WithAddressFilter(),
	systest.WithExecConfigOverride(func(c *gethexec.Config) { c.TransactionFiltering.EnableETHCallFilter = true }),
)

var rpcFilterTests = []systest.Scenario{
	systest.Test(testRunRPCFilterEstimateGasDirectAddress, withETHCallFilter),
	systest.Test(testRunRPCFilterEstimateGasDisabled, systest.WithAddressFilter()),
	systest.Test(testRunRPCFilterEthCallDirectAddress, withETHCallFilter),
	systest.Test(testRunRPCFilterEthCallDisabled, systest.WithAddressFilter()),
	systest.Test(testRunRPCFilterEthCallPreservesResultWithScheduledTxes,
		withETHCallFilter,
		// The follower is the unfiltered baseline. A node's filtering can't change after it's built.
		systest.WithMultiNode(systest.FollowerExecConfig(func(c *gethexec.Config, _ *systest.Env) {
			c.TransactionFiltering.EnableETHCallFilter = false
		})),
	),
}

// fundFilteredAndNormalUsers funds two accounts and filters the first.
func fundFilteredAndNormalUsers(env *systest.Env) (filtered, normal common.Address) {
	env.L2.Info.GenerateAccount("FilteredUser")
	env.L2.Info.GenerateAccount("NormalUser")
	env.L2.TransferBalance("Owner", "NormalUser", big.NewInt(1e18))
	env.L2.TransferBalance("Owner", "FilteredUser", big.NewInt(1e18))
	filtered = env.L2.Info.GetAddress("FilteredUser")
	normal = env.L2.Info.GetAddress("NormalUser")
	env.L2.SetFilteredAddresses(filtered)
	return filtered, normal
}

func testRunRPCFilterEstimateGasDirectAddress(env *systest.Env) {
	filtered, normal := fundFilteredAndNormalUsers(env)

	_, err := env.L2.Client.EstimateGas(env.Ctx, ethereum.CallMsg{From: normal, To: &filtered, Value: big.NewInt(1e12)})
	requireFilteredError(env, err, "eth_estimateGas to a filtered address")
	_, err = env.L2.Client.EstimateGas(env.Ctx, ethereum.CallMsg{From: filtered, To: &normal, Value: big.NewInt(1e12)})
	requireFilteredError(env, err, "eth_estimateGas from a filtered address")

	env.L2.EstimateGas(ethereum.CallMsg{From: normal, To: &normal, Value: big.NewInt(1e12)})
}

func testRunRPCFilterEstimateGasDisabled(env *systest.Env) {
	filtered, normal := fundFilteredAndNormalUsers(env)

	env.L2.EstimateGas(ethereum.CallMsg{From: normal, To: &filtered, Value: big.NewInt(1e12)})
}

func testRunRPCFilterEthCallDirectAddress(env *systest.Env) {
	filtered, normal := fundFilteredAndNormalUsers(env)

	_, err := env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{From: normal, To: &filtered, Value: big.NewInt(1e12)}, nil)
	requireFilteredError(env, err, "eth_call to a filtered address")
	_, err = env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{From: filtered, To: &normal, Value: big.NewInt(1e12)}, nil)
	requireFilteredError(env, err, "eth_call from a filtered address")
	_, err = env.L2.Client.CallContract(env.Ctx, ethereum.CallMsg{From: filtered, Value: big.NewInt(1e12)}, nil)
	requireFilteredError(env, err, "contract-creation eth_call from a filtered address")

	env.L2.CallContract(ethereum.CallMsg{From: normal, To: &normal, Value: big.NewInt(1e12)}, nil)
}

func testRunRPCFilterEthCallDisabled(env *systest.Env) {
	filtered, normal := fundFilteredAndNormalUsers(env)

	env.L2.CallContract(ethereum.CallMsg{From: normal, To: &filtered, Value: big.NewInt(1e12)}, nil)
}

// testRunRPCFilterEthCallPreservesResultWithScheduledTxes checks that filtering
// leaves an eth_call's result unchanged when the call schedules a retryable redeem.
func testRunRPCFilterEthCallPreservesResultWithScheduledTxes(env *systest.Env) {
	env.L2.Info.GenerateAccount("User")
	env.L2.Info.GenerateAccount("Unrelated")
	env.L2.TransferBalance("Owner", "User", big.NewInt(1e18))
	user := env.L2.Info.GetAddress("User")

	l1opts := env.L1.TransactOpts("Faucet")
	l1opts.Value = arbmath.BigMul(big.NewInt(1e12), big.NewInt(1e12))
	// A zero gas limit skips the auto-redeem and leaves the ticket for the redeem call.
	l1tx, err := env.L1.DelayedInbox().CreateRetryableTicket(
		&l1opts, user, big.NewInt(1e6), big.NewInt(1e16), user, user,
		big.NewInt(0), big.NewInt(l2pricing.InitialBaseFeeWei*2), nil)
	env.Require(err, "CreateRetryableTicket")
	ticket := env.LookupL2Tx(env.L1.EnsureTxSucceeded(l1tx))
	env.L1.WaitForDelayBlocks()
	ticketReceipt, err := env.L2.WaitForTx(ticket, 30*time.Second)
	env.Require(err, "ticket on the sequencer")
	_, err = env.Follower().WaitForTx(ticket, 30*time.Second)
	env.Require(err, "ticket on the follower")

	retryableABI, err := precompilesgen.ArbRetryableTxMetaData.GetAbi()
	env.Require(err)
	redeemData, err := retryableABI.Pack("redeem", ticket.Hash())
	env.Require(err)
	retryableAddr := types.ArbRetryableTxAddress
	redeem := ethereum.CallMsg{From: user, To: &retryableAddr, Data: redeemData}
	// Every call reads the ticket's block because the sequencer's head can run ahead of the follower's.
	block := ticketReceipt.BlockNumber

	unfiltered := env.Follower().CallContract(redeem, block)
	emptyList := env.L2.CallContract(redeem, block)
	env.True(bytes.Equal(unfiltered, emptyList),
		"empty filter list changed the result: unfiltered %x, filtered %x", unfiltered, emptyList)

	env.L2.SetFilteredAddresses(env.L2.Info.GetAddress("Unrelated"))
	unrelatedListed := env.L2.CallContract(redeem, block)
	env.True(bytes.Equal(emptyList, unrelatedListed),
		"filtering an uninvolved address changed the result: before %x, after %x", emptyList, unrelatedListed)

	env.L2.SetFilteredAddresses(user)
	_, err = env.L2.Client.CallContract(env.Ctx, redeem, block)
	requireFilteredError(env, err, "redeem eth_call from a filtered address")
}
