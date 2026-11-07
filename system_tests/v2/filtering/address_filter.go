// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"fmt"
	"math/big"

	"github.com/offchainlabs/nitro/execution/gethexec/eventfilter"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func init() {
	systest.Test(testRunAddressFilterStaticCall, systest.WithAddressFilter())
	systest.Test(testRunAddressFilterSelfdestruct, systest.WithAddressFilter())
	systest.Test(testRunAddressFilterSelfdestructOnConstruct, systest.WithAddressFilter())
	systest.Test(testRunAddressFilterWithFilteredEvents, systest.WithAddressFilter(), withTransferEventRules)
}

const transferEvent = "Transfer(address,address,uint256)"

// withTransferEventRules filters the ERC-20 and ERC-1155 transfer events by
// the addresses in their topics.
var withTransferEventRules = systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
	c.Exec.TransactionFiltering.EventFilter.Rules = []eventfilter.EventRule{
		transferEventRule(transferEvent, 1, 2),
		transferEventRule("TransferSingle(address,address,address,uint256,uint256)", 2, 3),
		transferEventRule("TransferBatch(address,address,address,uint256[],uint256[])", 2, 3),
	}
})

func transferEventRule(event string, topicAddresses ...int) eventfilter.EventRule {
	selector, _, err := eventfilter.CanonicalSelectorFromEvent(event)
	if err != nil {
		panic(fmt.Sprintf("event rule %q: %v", event, err))
	}
	return eventfilter.EventRule{Event: event, Selector: selector, TopicAddresses: topicAddresses}
}

// testRunAddressFilterStaticCall checks a STATICCALL to a filtered address inside a
// state-changing tx.
func testRunAddressFilterStaticCall(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	_, caller := deployAddressFilterTest(env, &auth)
	targetAddr, _ := deployAddressFilterTest(env, &auth)

	env.L2.SetFilteredAddresses(targetAddr)

	_, err := caller.StaticcallTargetInTx(&auth, targetAddr)
	requireFilteredError(env, err, "a STATICCALL to a filtered address")

	cleanTargetAddr, _ := deployAddressFilterTest(env, &auth)
	env.L2.Succeeds(caller.StaticcallTargetInTx(&auth, cleanTargetAddr))
}

func testRunAddressFilterSelfdestruct(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	_, contract := deployAddressFilterTest(env, &auth)
	env.L2.Info.GenerateAccount("FilteredBeneficiary")
	filtered := env.L2.Info.GetAddress("FilteredBeneficiary")

	env.L2.SetFilteredAddresses(filtered)

	_, err := contract.SelfDestructTo(&auth, filtered)
	requireFilteredError(env, err, "a SELFDESTRUCT to a filtered beneficiary")

	_, cleanContract := deployAddressFilterTest(env, &auth)
	env.L2.Info.GenerateAccount("CleanBeneficiary")
	env.L2.Succeeds(cleanContract.SelfDestructTo(&auth, env.L2.Info.GetAddress("CleanBeneficiary")))
}

// testRunAddressFilterSelfdestructOnConstruct covers a SELFDESTRUCT in the constructor,
// which EIP-6780 treats differently from a SELFDESTRUCT in a later call.
func testRunAddressFilterSelfdestructOnConstruct(env *systest.Env) {
	env.L2.Info.GenerateAccount("Deployer")
	env.L2.Info.GenerateAccount("FilteredBeneficiary")
	env.L2.Info.GenerateAccount("CleanBeneficiary")
	env.L2.TransferBalance("Owner", "Deployer", big.NewInt(1e18))
	filtered := env.L2.Info.GetAddress("FilteredBeneficiary")

	env.L2.SetFilteredAddresses(filtered)

	auth := env.L2.TransactOpts("Deployer")
	auth.Value = big.NewInt(1e15)
	_, _, _, err := localgen.DeploySelfDestructInConstructorWithDestination(&auth, env.L2.Client, filtered)
	requireFilteredError(env, err, "a constructor SELFDESTRUCT to a filtered beneficiary")

	_, tx, _, err := localgen.DeploySelfDestructInConstructorWithDestination(&auth, env.L2.Client, env.L2.Info.GetAddress("CleanBeneficiary"))
	env.L2.Succeeds(tx, err)
}

func testRunAddressFilterWithFilteredEvents(env *systest.Env) {
	auth := env.L2.TransactOpts("Owner")
	_, contract := deployAddressFilterTest(env, &auth)
	env.L2.Info.GenerateAccount("FilteredBeneficiary")
	env.L2.Info.GenerateAccount("CleanBeneficiary")
	filtered := env.L2.Info.GetAddress("FilteredBeneficiary")
	clean := env.L2.Info.GetAddress("CleanBeneficiary")

	env.L2.SetFilteredAddresses(filtered)

	_, err := contract.EmitTransfer(&auth, auth.From, filtered)
	requireFilteredError(env, err, "a Transfer to a filtered address")
	_, err = contract.EmitTransfer(&auth, filtered, auth.From)
	requireFilteredError(env, err, "a Transfer from a filtered address")

	env.L2.Succeeds(contract.EmitTransfer(&auth, auth.From, clean))
	env.L2.Succeeds(contract.EmitTransfer(&auth, clean, auth.From))

	_, err = contract.EmitTransferSingle(&auth, auth.From, clean, filtered)
	requireFilteredError(env, err, "a TransferSingle to a filtered address")
	_, err = contract.EmitTransferSingle(&auth, auth.From, filtered, clean)
	requireFilteredError(env, err, "a TransferSingle from a filtered address")

	_, err = contract.EmitTransferBatch(&auth, auth.From, clean, filtered)
	requireFilteredError(env, err, "a TransferBatch to a filtered address")
	_, err = contract.EmitTransferBatch(&auth, auth.From, filtered, clean)
	requireFilteredError(env, err, "a TransferBatch from a filtered address")

	// An event without a rule passes whatever address it carries.
	env.L2.Succeeds(contract.EmitUnfiltered(&auth, filtered))
}
