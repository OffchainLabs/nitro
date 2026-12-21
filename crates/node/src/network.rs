// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Arbitrum network builder.

use eyre::bail;
use reth_chainspec::Hardforks;
use reth_network::{NetworkHandle, NetworkManager, PeersInfo, primitives::BasicNetworkPrimitives};
use reth_node_builder::{BuilderContext, FullNodeTypes, NodeTypes, components::NetworkBuilder};
use reth_node_types::PrimitivesTy;
use reth_transaction_pool::{PoolPooledTx, PoolTransaction, TransactionPool};
use tracing::info;

/// Builder for Arbitrum P2P networking.
///
/// Delegates to reth's standard network stack with discovery disabled, as in Nitro.
#[derive(Debug, Default, Clone, Copy)]
pub struct ArbNetworkBuilder;

impl<Node, Pool> NetworkBuilder<Node, Pool> for ArbNetworkBuilder
where
    Node: FullNodeTypes<Types: NodeTypes<ChainSpec: Hardforks>>,
    Pool: TransactionPool<
            Transaction: PoolTransaction<Consensus = reth_node_types::TxTy<Node::Types>>,
        > + Unpin
        + 'static,
{
    type Network =
        NetworkHandle<BasicNetworkPrimitives<PrimitivesTy<Node::Types>, PoolPooledTx<Pool>>>;

    async fn build_network(
        self,
        ctx: &BuilderContext<Node>,
        pool: Pool,
    ) -> eyre::Result<Self::Network> {
        if ctx.config().network.snap_v2 {
            bail!(
                "--snap.v2 is not supported: it would serve state ranges from the database over P2P"
            );
        }
        let config = ctx.build_network_config(ctx.network_config_builder()?.disable_discovery());
        let network = NetworkManager::builder(config).await?;
        let handle = ctx.start_network(network, pool);
        info!(target: "reth::cli", enode=%handle.local_node_record(), "P2P networking initialized");
        Ok(handle)
    }
}
