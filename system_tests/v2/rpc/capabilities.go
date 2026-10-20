// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package rpc

import (
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var archiveNode = systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
	c.Exec.Caching.Archive = true
	c.Exec.Caching.StateHistory = gethexec.DefaultArchiveNodeStateHistory
})

const inMemoryBlocks = 256

var inMemoryWindow = systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
	c.Exec.Caching.BlockCount = inMemoryBlocks
	c.Exec.Caching.PathdbMaxDiffLayers = inMemoryBlocks
})

var capabilitiesTests = []systest.Scenario{
	systest.Test(testCapabilities(0, uint64(gethexec.DefaultCachingConfig.PathdbMaxDiffLayers)),
		systest.Named("CapabilitiesPathArchive"), systest.WithStateScheme(systest.StateSchemePath), archiveNode),
	systest.Test(testCapabilities(0, 0),
		systest.Named("CapabilitiesHashArchive"), systest.WithStateScheme(systest.StateSchemeHash), archiveNode),
	systest.Test(testCapabilities(inMemoryBlocks, inMemoryBlocks),
		systest.Named("CapabilitiesFullNode"), inMemoryWindow),
}

type capabilityResource struct {
	OldestBlock    *hexutil.Uint64 `json:"oldestBlock"`
	DeleteStrategy *struct {
		RetentionBlocks hexutil.Uint64 `json:"retentionBlocks"`
	} `json:"deleteStrategy"`
}

// retentionBlocks is zero when the resource keeps its whole history.
func (r capabilityResource) retentionBlocks() uint64 {
	if r.DeleteStrategy == nil {
		return 0
	}
	return uint64(r.DeleteStrategy.RetentionBlocks)
}

func testCapabilities(stateRetention, stateProofsRetention uint64) systest.Scenario {
	return func(env *systest.Env) {
		var caps struct {
			State       capabilityResource `json:"state"`
			StateProofs capabilityResource `json:"stateproofs"`
			Tx          capabilityResource `json:"tx"`
		}
		env.Require(env.L2.Client.Client().CallContext(env.Ctx, &caps, "eth_capabilities"))

		env.True(caps.State.OldestBlock != nil && *caps.State.OldestBlock == 0, "state.oldestBlock: %v", caps.State.OldestBlock)
		env.Equal(stateRetention, caps.State.retentionBlocks(), "state retention")
		env.Equal(stateProofsRetention, caps.StateProofs.retentionBlocks(), "stateproofs retention")
		// systest always builds the chain with the default tx indexer.
		env.Equal(gethexec.ConfigDefault.TxIndexer.TxLookupLimit, caps.Tx.retentionBlocks(), "tx retention")
	}
}
