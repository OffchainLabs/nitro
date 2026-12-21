// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/cmd/transaction-filterer/api"
	"github.com/offchainlabs/nitro/cmd/transaction-filterer/pruner"
	"github.com/offchainlabs/nitro/cmd/transaction-filterer/submitter"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

type filtererService struct {
	sub    *submitter.Submitter
	rpcURL string
}

// transactionFilterer starts a transaction-filterer service. Once the scenario
// hands it a sequencer client, the service adds each hash the delayed sequencer
// halts on to the onchain filter as Filterer.
var transactionFilterer = systest.NewPreBuild(func(s *systest.PreBuildEnv) filtererService {
	s.L2Info.GenerateAccount("Filterer")
	opts := s.L2Info.GetDefaultTransactOpts("Filterer", s.Ctx)
	sub := submitter.New(&opts, nil)
	stackConfig := api.DefaultStackConfig
	stackConfig.HTTPPort, stackConfig.WSPort, stackConfig.AuthPort = 0, 0, 0
	stack, err := api.NewStack(&stackConfig, sub.FilterQueue)
	if err != nil {
		s.T.Fatalf("transaction-filterer stack: %v", err)
	}
	sub.Start(s.T.Context())
	s.T.Cleanup(sub.StopAndWait)
	if err := stack.Start(); err != nil {
		s.T.Fatalf("start transaction-filterer stack: %v", err)
	}
	s.T.Cleanup(func() { _ = stack.Close() })
	return filtererService{sub: sub, rpcURL: stack.HTTPEndpoint()}
})

// withTransactionFilterer starts transactionFilterer and points the sequencer at it.
var withTransactionFilterer = systest.Compose(
	systest.WithPreBuild(transactionFilterer),
	systest.WithNodeConfig(func(c *systest.NodeConfig, env *systest.Env) {
		c.Exec.TransactionFiltering.TransactionFiltererRPCClient.URL = transactionFilterer.Get(env).rpcURL
	}),
)

func init() {
	systest.Test(testRunTransactionFiltererPruner, withFilteredDelayedSequencing, withTransactionFilterer)
}

// startTransactionFilterer funds Filterer and makes it a transaction filterer, so
// the service can add hashes once the scenario hands it a sequencer client.
func startTransactionFilterer(env *systest.Env) *submitter.Submitter {
	env.L2.TransferBalance("Owner", "Filterer", big.NewInt(1e18))
	env.L2.AddTransactionFilterer("Filterer")
	return transactionFilterer.Get(env).sub
}

// testRunTransactionFiltererPruner checks that the pruner removes an onchain filter
// entry only once the child chain has finalized the delayed message behind it.
func testRunTransactionFiltererPruner(env *systest.Env) {
	sub := startTransactionFilterer(env)
	env.L2.Info.GenerateAccount("FilteredUser")
	env.L2.Info.GenerateAccount("Sender")
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
	env.L2.SetFilteredAddresses(env.L2.Info.GetAddress("FilteredUser"))

	delayedTx := env.L2.Info.PrepareTx("Sender", "FilteredUser", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	l1Receipt := env.PostSignedTxToDelayedInbox(delayedTx)
	env.L1.WaitForDelayBlocks()
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{delayedTx.Hash()})
	env.Require(sub.SetSequencerClient(nil, env.L2.Client))
	env.L2.WaitForDelayedSequencerResume()
	receipt := env.L2.WaitForReceipt(delayedTx.Hash())

	manager := systest.Bind(env.L2, precompilesgen.NewArbFilteredTransactionsManager, types.ArbFilteredTransactionsManagerAddress)
	isFiltered := func() bool {
		filtered, err := manager.IsTransactionFiltered(env.L2.CallOpts(), delayedTx.Hash())
		env.Require(err)
		return filtered
	}
	env.True(isFiltered(), "the tx should be filtered once the sequencer resumes")

	// The parent chain reports latest rounded down to 32 as finalized. The child
	// chain never finalizes on its own here, so the scenario sets its finalized head.
	if head, target := env.L1.BlockNumber(), l1Receipt.BlockNumber.Uint64()+32; head < target {
		env.L1.AdvanceBlocks(int(target - head)) // #nosec G115
	}
	l2Chain := env.L2.Internals().Exec.Backend.BlockChain()
	beforeTx := l2Chain.GetHeaderByNumber(receipt.BlockNumber.Uint64() - 1)
	env.NotNil(beforeTx, "header before the delayed tx's block")
	l2Chain.SetFinalized(beforeTx)

	pruneConfig := pruner.Config{
		Enable:               true,
		PollInterval:         200 * time.Millisecond,
		ParentBlockChunkSize: 10000,
	}
	pruneConfig.ParentChain.Bridge = env.L1.Info.GetAddress("Bridge").Hex()
	// The harness's parent-chain client emulates the finalized tag, so it's
	// injected rather than dialed.
	filterPruner, err := pruner.NewWithClients(pruneConfig, env.L2.ChainID().Int64(), env.L1.Client, env.L2.Client, sub.UnfilterQueue)
	env.Require(err)
	filterPruner.Start(env.Ctx)
	env.Cleanup(filterPruner.StopAndWait)

	env.Never("the pruner unfilters the tx before its delayed message is finalized", 5*pruneConfig.PollInterval,
		func() bool { return !isFiltered() })

	l2Chain.SetFinalized(l2Chain.CurrentBlock())
	env.WaitFor("the pruner to unfilter the tx", func() bool { return !isFiltered() })
}
