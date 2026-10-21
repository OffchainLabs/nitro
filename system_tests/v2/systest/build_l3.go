// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"math"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbnode"
)

const l3ChainID = 333333

// buildL3 deploys an L3 rollup on env.L2 and starts the L3 sequencer and its
// followers. The returned cleanup stops them, then runs baseCleanup.
func buildL3(t *testing.T, ctx context.Context, o overrides, env *Env, baseCleanup func()) func() {
	t.Helper()
	spec := env.Spec

	cleanup := func() {
		for _, f := range slices.Backward(env.L3Followers) {
			f.stopNode()
		}
		if env.L3 != nil {
			env.L3.stopNode()
		}
		baseCleanup()
	}
	rb := rollbackGuard{e: env}
	rb.stage(cleanup)
	defer rb.run()

	env.L2.parentOfL3 = true
	fundL3ParentAccounts(env.L2)

	chainConfig := chainConfigFor(spec, overrides{})
	chainConfig.ChainID = big.NewInt(l3ChainID)
	wasmModuleRoot := env.L2.boot.wasmRoot
	// An Arbitrum parent chain has no blobs.
	addresses, initMsg := deployRollup(t, ctx, env.L2.Info, env.L2.Client, chainConfig, wasmModuleRoot,
		rollupDeployParams{ConfirmPeriodBlocks: defaultConfirmPeriodBlocks}, false, nil)
	cfg := configureNode(t, env, spec, overrides{}, nodeSpec{}, arbnode.ConfigDefaultL1Test(), addresses, func(*NodeConfig) {}, func(*NodeConfig) {})

	seqTxOpts, dataSigner := sequencerCredentials(ctx, env.L2.Info)
	l3Info := newL2Info(t, chainConfig, nil)
	h := &L2Handle{
		ChainHandle: ChainHandle{Info: l3Info, e: env, name: "l3"},
		boot: &nodeBoot{
			t: t, ctx: ctx,
			nodeCfg: cfg.Node, execCfg: cfg.Exec, stackCfg: cfg.Stack, chainCfg: chainConfig,
			initData: l3Info.ArbInitData, initMsg: initMsg, l1Client: env.L2.Client, addresses: cfg.Rollup,
			posterTxOpts: seqTxOpts, dataSigner: dataSigner, wasmRoot: wasmModuleRoot,
		},
	}
	bootNode(h)
	env.L3 = h

	for i, fs := range o.L3Followers {
		fp := followerParams{name: followerName("l3-follower", i), spec: fs}
		env.L3Followers = append(env.L3Followers, buildFollowerNode(t, ctx, spec, overrides{}, env, env.L2.Info, env.L3, addresses, fp))
	}

	rb.commit()
	return cleanup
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
	l2.SendWaitTestTransactions(txs)
}
