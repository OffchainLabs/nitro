// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package batching

import (
	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// newBatchPoster builds an unstarted batch poster over the sequencer's node, posting from the L1
// Sequencer account.
func newBatchPoster(env *systest.Env, cfg arbnode.BatchPosterConfig) *arbnode.BatchPoster {
	// The harness makes the same change to node config, because the gas-delta probe is
	// unreliable on Amsterdam. Only Amsterdam headers carry a block access list hash.
	if cfg.ParentChainEip7623 == "auto" && env.L1.HeaderByNumber(nil).BlockAccessListHash != nil {
		cfg.ParentChainEip7623 = "yes"
	}
	node := env.L2.Consensus
	txOpts := env.L1.TransactOpts("Sequencer")
	poster, err := arbnode.NewBatchPoster(env.Ctx, &arbnode.BatchPosterOpts{
		L1Reader:             node.L1Reader,
		BatchMetadataFetcher: node.GetParentChainDataSource(),
		Streamer:             node.TxStreamer,
		VersionGetter:        env.L2.ExecNode,
		SyncMonitor:          node.SyncMonitor,
		Config:               func() *arbnode.BatchPosterConfig { return &cfg },
		DeployInfo:           node.DeployInfo,
		TransactOpts:         &txOpts,
		ParentChain:          node.ParentChain,
		ChainConfig:          node.TxStreamer.ChainConfig(),
	})
	env.Require(err, "NewBatchPoster")
	return poster
}
