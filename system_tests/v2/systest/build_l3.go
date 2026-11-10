// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbnode"
)

const l3ChainID = 333333

// buildL3 deploys an L3 rollup on `env.L2` and starts the L3 sequencer.
func buildL3(r *buildRun) {
	t, ctx, env := r.t, r.ctx, r.e
	t.Helper()
	spec := env.Spec

	env.L2.parentOfL3 = true
	fundL3ParentAccounts(env.L2)

	chainConfig := chainConfigFor(t, spec, overrides{})
	chainConfig.ChainID = big.NewInt(l3ChainID)
	wasmModuleRoot := env.L2.boot.wasmRoot
	// An Arbitrum parent chain has no blobs.
	addresses, initMsg := deployRollup(t, ctx, env.L2.Info, env.L2.Client, chainConfig, wasmModuleRoot,
		rollupDeployParams{ConfirmPeriodBlocks: defaultConfirmPeriodBlocks}, false, r.o.L3RollupConfig)
	registerRollup(env.L2.Info, addresses)
	cfg := newNodeConfig(t, spec, arbnode.ConfigDefaultL1Test(), addresses)
	// The L3 nodes read the L2 over HTTP, as a production node does, so the L2
	// sequencer's `Stack.HTTPModules` decides which methods they can call.
	parentClient := dialOptional(t, env.L2.stack.HTTPEndpoint())
	r.onStop(parentClient.Close)

	seqTxOpts, dataSigner := sequencerCredentials(ctx, env.L2.Info)
	l3Info := newL2Info(t, chainConfig, nil)
	h := &L2Handle{
		ChainHandle: ChainHandle{Info: l3Info, e: env, name: "l3"},
		boot: &nodeBoot{
			t: t, ctx: ctx,
			nodeCfg: cfg.Node, execCfg: cfg.Exec, stackCfg: cfg.Stack, chainCfg: chainConfig,
			initData: l3Info.ArbInitData, initMsg: initMsg, l1Client: parentClient, addresses: cfg.Rollup,
			posterTxOpts: seqTxOpts, dataSigner: dataSigner, wasmRoot: wasmModuleRoot,
		},
	}
	bootNode(h)
	env.L3 = h
	r.onStop(h.stopNode)
}

// fundL3ParentAccounts creates on the L2 each account the L3 rollup deploy and
// the L3 nodes sign with, funded from the Faucet. An account the scenario
// already declared keeps its genesis balance.
func fundL3ParentAccounts(l2 *L2Handle) {
	l2.e.t.Helper()
	var txs []*types.Transaction
	for _, name := range defaultL1Accounts {
		if l2.Info.HasAccount(name) {
			continue
		}
		l2.Info.GenerateAccount(name)
		txs = append(txs, l2.Info.PrepareTx("Faucet", name, l2.Info.TransferGas, big.NewInt(math.MaxInt64), nil))
	}
	l2.SendAll(txs)
}
