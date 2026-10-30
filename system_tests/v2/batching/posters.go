// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package batching

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/arbnode"
	dataposterconfig "github.com/offchainlabs/nitro/arbnode/dataposter/config"
	"github.com/offchainlabs/nitro/arbnode/dataposter/externalsignertest"
	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
	"github.com/offchainlabs/nitro/solgen/go/upgrade_executorgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// newBatchPoster builds an unstarted batch poster over the sequencer's node, posting from the L1
// Sequencer account unless cfg names an external signer. Each poster gets its own copy of cfg,
// because NewBatchPoster calling Validate() on a shared one would race.
func newBatchPoster(env *systest.Env, cfg arbnode.BatchPosterConfig) *arbnode.BatchPoster {
	cfg = posterConfigForL1(env, cfg)
	return newBatchPosterReading(env, func() *arbnode.BatchPosterConfig { return &cfg })
}

func posterConfigForL1(env *systest.Env, cfg arbnode.BatchPosterConfig) arbnode.BatchPosterConfig {
	// The harness makes the same change to node config, because the gas-delta probe is
	// unreliable on Amsterdam. Only Amsterdam headers carry a block access list hash.
	if cfg.ParentChainEip7623 == "auto" && env.L1.HeaderByNumber(nil).BlockAccessListHash != nil {
		cfg.ParentChainEip7623 = "yes"
	}
	return cfg
}

// newBatchPosterReading is newBatchPoster for a scenario that changes the poster's config between posts.
func newBatchPosterReading(env *systest.Env, fetch arbnode.BatchPosterConfigFetcher) *arbnode.BatchPoster {
	in := env.L2.Internals()
	node := in.Consensus
	txOpts := env.L1.TransactOpts("Sequencer")
	poster, err := arbnode.NewBatchPoster(env.Ctx, &arbnode.BatchPosterOpts{
		L1Reader:             node.L1Reader,
		BatchMetadataFetcher: node.GetParentChainDataSource(),
		Streamer:             node.TxStreamer,
		VersionGetter:        in.Exec,
		SyncMonitor:          node.SyncMonitor,
		Config:               fetch,
		DeployInfo:           node.DeployInfo,
		TransactOpts:         &txOpts,
		ParentChain:          node.ParentChain,
		ChainConfig:          node.TxStreamer.ChainConfig(),
	})
	env.Require(err, "NewBatchPoster")
	return poster
}

// externalSigner starts a TLS signing server with a fresh key, for a poster's
// DataPoster.ExternalSigner config.
var externalSigner = systest.NewPreBuild(func(s *systest.PreBuildEnv) *externalsignertest.SignerServer {
	srv := externalsignertest.NewServer(s.T)
	go func() {
		if err := srv.Start(); err != nil {
			s.T.Errorf("external signer server: %v", err)
		}
	}()
	return srv
})

// authorizeBatchPoster lets addr post batches to the sequencer inbox and sends addr funds on L1.
func authorizeBatchPoster(env *systest.Env, addr common.Address, funds *big.Int) {
	deployInfo := env.L2.RollupAddresses()
	upgradeExecutor, err := upgrade_executorgen.NewUpgradeExecutor(deployInfo.UpgradeExecutor, env.L1.Client)
	env.Require(err)
	sequencerInboxABI, err := bridgegen.SequencerInboxMetaData.GetAbi()
	env.Require(err)
	setIsBatchPoster, err := sequencerInboxABI.Pack("setIsBatchPoster", addr, true)
	env.Require(err)
	ownerOpts := env.L1.TransactOpts("RollupOwner")
	authorizeTx, err := upgradeExecutor.ExecuteCall(&ownerOpts, deployInfo.SequencerInbox, setIsBatchPoster)
	env.Require(err)
	fundTx := env.L1.Info.PrepareTxTo("Faucet", &addr, env.L1.Info.TransferGas, funds, nil)
	env.L1.Send(fundTx)
	env.L1.Succeeds(authorizeTx, nil)
}

// externalSignerConfig returns cfg posting through srv instead of the L1 Sequencer key.
func externalSignerConfig(env *systest.Env, cfg arbnode.BatchPosterConfig, srv *externalsignertest.SignerServer) arbnode.BatchPosterConfig {
	signerCfg, err := dataposterconfig.ExternalSignerTestConfig(srv.Address, srv.URL())
	env.Require(err)
	cfg.DataPoster.ExternalSigner = *signerCfg
	return cfg
}
