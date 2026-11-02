// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Arbitrum node builder.
//!
//! Provides the node type definition and component builders
//! needed to launch an Arbitrum reth node.

pub mod addons;
pub mod args;
mod block_caches;
pub mod chainspec;
pub mod consensus;
pub mod engine;
pub mod error;
mod finality;
pub mod flush;
pub mod genesis;
pub mod launcher;
pub mod network;
pub mod payload;
pub mod persistence;
pub mod pool;
pub mod producer;
mod progress;
pub mod state_root;
pub mod validator;

use std::sync::Arc;

use alloy_consensus::{Block, Header};
use alloy_rpc_types_eth::BlockNumberOrTag;
use arb_evm::ArbEvmConfig;
use arb_payload::ArbEngineTypes;
use arb_primitives::{ArbPrimitives, ArbReceipt, ArbTransactionSigned};
use arb_rpc::{
    ArbApiHandler, ArbApiServer, ArbEthApiBuilder, NitroExecutionApiServer, NitroExecutionHandler,
    stylus_debug::{StylusDebugHandler, StylusDebugServer},
};
pub use error::{GenesisError, LauncherError};
use eyre::bail;
use reth_chain_state::CanonicalInMemoryState;
use reth_engine_primitives::DEFAULT_BACKFILL_RUN_THRESHOLD;
use reth_node_builder::{
    BuilderContext, FullNodeComponents, FullNodeTypes, Node, NodeAdapter, NodeTypes,
    components::{ComponentsBuilder, ConsensusBuilder, ExecutorBuilder},
    rpc::{BasicEngineApiBuilder, BasicEngineValidatorBuilder, RpcAddOns, RpcContext},
};
use reth_provider::{
    BlockNumReader, BlockReaderIdExt, HeaderProvider, ProviderError, StateProviderFactory,
    StateReader,
};
use reth_rpc_builder::config::RethRpcServerConfig;
use reth_storage_api::{CanonChainTracker, EthStorage};

use crate::{
    addons::ArbPayloadValidatorBuilder,
    args::RollupArgs,
    chainspec::ArbChainSpec,
    consensus::ArbConsensus,
    launcher::register_shutdown_flush,
    network::ArbNetworkBuilder,
    payload::ArbPayloadServiceBuilder,
    pool::ArbPoolBuilder,
    producer::{ArbBlockProducer, InMemoryStateAccess},
    progress::run_progress_reporter,
};

/// Arbitrum RPC add-ons type alias.
pub type ArbAddOns<N> = RpcAddOns<
    N,
    ArbEthApiBuilder,
    ArbPayloadValidatorBuilder,
    BasicEngineApiBuilder<ArbPayloadValidatorBuilder>,
    BasicEngineValidatorBuilder<ArbPayloadValidatorBuilder>,
>;

/// Arbitrum storage type.
pub type ArbStorage = EthStorage<ArbTransactionSigned>;

/// Arbitrum node configuration.
#[derive(Debug, Clone, Default)]
pub struct ArbNode {
    /// Rollup CLI arguments.
    pub args: RollupArgs,
}

impl ArbNode {
    /// Create a new Arbitrum node configuration.
    pub fn new(args: RollupArgs) -> Self {
        Self { args }
    }

    /// Returns a [`ComponentsBuilder`] configured for Arbitrum.
    pub fn components<N>() -> ComponentsBuilder<
        N,
        ArbPoolBuilder,
        ArbPayloadServiceBuilder,
        ArbNetworkBuilder,
        ArbExecutorBuilder,
        ArbConsensusBuilder,
    >
    where
        N: FullNodeTypes<Types: NodeTypes<ChainSpec = ArbChainSpec, Primitives = ArbPrimitives>>,
    {
        ComponentsBuilder::default()
            .node_types::<N>()
            .pool(ArbPoolBuilder)
            .executor(ArbExecutorBuilder)
            .payload(ArbPayloadServiceBuilder)
            .network(ArbNetworkBuilder)
            .consensus(ArbConsensusBuilder)
    }
}

impl NodeTypes for ArbNode {
    type Primitives = ArbPrimitives;
    type ChainSpec = ArbChainSpec;
    type Storage = ArbStorage;
    type Payload = ArbEngineTypes;
}

impl<N> Node<N> for ArbNode
where
    N: FullNodeTypes<Types = Self>,
    N::Provider: CanonChainTracker<Header = Header>
        + InMemoryStateAccess<Primitives = ArbPrimitives>
        + StateReader<Receipt = ArbReceipt>,
{
    type ComponentsBuilder = ComponentsBuilder<
        N,
        ArbPoolBuilder,
        ArbPayloadServiceBuilder,
        ArbNetworkBuilder,
        ArbExecutorBuilder,
        ArbConsensusBuilder,
    >;

    type AddOns =
        ArbAddOns<
            NodeAdapter<
                N,
                <Self::ComponentsBuilder as reth_node_builder::components::NodeComponentsBuilder<
                    N,
                >>::Components,
            >,
        >;

    fn components_builder(&self) -> Self::ComponentsBuilder {
        Self::components()
    }

    fn add_ons(&self) -> Self::AddOns {
        RpcAddOns::new(
            ArbEthApiBuilder::default(),
            ArbPayloadValidatorBuilder,
            BasicEngineApiBuilder::default(),
            BasicEngineValidatorBuilder::default(),
            Default::default(),
            Default::default(),
        )
        .extend_rpc_modules(register_arb_rpc)
    }
}

/// EVM config and consensus for reth's offline commands (`re-execute`,
/// `import`, `stage`), so they run the node's ArbOS logic, not stock Ethereum.
pub fn cli_components(
    chain_spec: Arc<ArbChainSpec>,
) -> (ArbEvmConfig<ArbChainSpec>, Arc<ArbConsensus<ArbChainSpec>>) {
    let allow_debug = chain_spec.allow_debug_precompiles();
    (
        ArbEvmConfig::for_offline_execution(chain_spec.clone(), allow_debug),
        Arc::new(ArbConsensus::new_verifying(chain_spec)),
    )
}

/// Builder for the Arbitrum EVM executor component.
#[derive(Debug, Default, Clone, Copy)]
pub struct ArbExecutorBuilder;

impl<N> ExecutorBuilder<N> for ArbExecutorBuilder
where
    N: FullNodeTypes<Types: NodeTypes<ChainSpec = ArbChainSpec, Primitives = ArbPrimitives>>,
{
    type EVM = ArbEvmConfig<ArbChainSpec>;

    async fn build_evm(self, ctx: &BuilderContext<N>) -> eyre::Result<Self::EVM> {
        if ctx.config().jit.enabled {
            bail!("arb-reth does not support JIT compilation (--jit)");
        }
        if ctx.config().engine.txpool_prewarming_enabled {
            bail!(
                "--engine.txpool-prewarming is not supported: the block producer bypasses the engine tree that drives it"
            );
        }
        if ctx.config().engine.prewarm_reuse {
            bail!(
                "--engine.prewarm-reuse is not supported: the block producer bypasses the engine tree that reuses prewarmed results"
            );
        }
        if ctx.config().engine.backfill_run_threshold != DEFAULT_BACKFILL_RUN_THRESHOLD {
            bail!(
                "--engine.backfill-threshold is not supported: the block producer follows Nitro messages, not the engine tree's sync"
            );
        }
        if ctx.config().engine.num_state_masking_blocks() != 0 {
            bail!(
                "--engine.num-state-masking-blocks is not supported: the block producer always persists full state; flushing is set by ARB_FLUSH_INTERVAL"
            );
        }
        let rpc_cache = ctx.config().rpc.eth_config().cache;
        if rpc_cache.cache_computed_bals || rpc_cache.prewarm_bals.is_some() {
            bail!(
                "--rpc-cache.cache-computed-bals and --rpc-cache.prewarm-bals are not supported: eth_getBlockAccessList is unsupported on Arbitrum"
            );
        }
        let chain_spec = ctx.chain_spec();
        let allow_debug = chain_spec.allow_debug_precompiles();
        Ok(ArbEvmConfig::with_allow_debug_precompiles(
            chain_spec,
            allow_debug,
        ))
    }
}

/// Registers the `arb_` and `nitroexecution_` RPC namespaces.
fn register_arb_rpc<N, EthApi>(ctx: RpcContext<'_, N, EthApi>) -> eyre::Result<()>
where
    N: FullNodeComponents<
            Types: NodeTypes<ChainSpec = ArbChainSpec, Primitives = ArbPrimitives>,
            Provider: BlockNumReader
                          + BlockReaderIdExt<Block = Block<ArbTransactionSigned>>
                          + HeaderProvider
                          + StateProviderFactory
                          + StateReader<Receipt = ArbReceipt>
                          + InMemoryStateAccess<Primitives = ArbPrimitives>
                          + CanonChainTracker<Header = Header>,
        >,
    EthApi: reth_rpc_eth_api::FullEthApiTypes
        + reth_rpc_eth_api::helpers::TraceExt
        + Clone
        + Send
        + Sync
        + 'static,
{
    let arb_api = ArbApiHandler::new(ctx.provider().clone());
    ctx.modules.merge_configured(arb_api.into_rpc())?;

    // Override debug_traceTransaction so the `stylusTracer` named
    // option returns the cached host-I/O records; everything else
    // forwards to the standard handler.
    {
        let debug_api = ctx.registry.debug_api();
        let forwarder: arb_rpc::stylus_debug::DebugForwarder =
            std::sync::Arc::new(move |tx_hash, opts| {
                let api = debug_api.clone();
                Box::pin(async move {
                    api.debug_trace_transaction(tx_hash, opts.unwrap_or_default())
                        .await
                        .map_err(Into::into)
                })
            });
        let stylus_debug = StylusDebugHandler::new(forwarder);
        ctx.modules
            .add_or_replace_configured(stylus_debug.into_rpc())?;
    }

    // traceChain bypasses the Arbitrum executor, so its traces are wrong.
    ctx.modules.remove_method_from_configured("debug_subscribe");
    ctx.modules
        .remove_method_from_configured("debug_unsubscribe");

    let chain_spec: Arc<ArbChainSpec> = ctx.config().chain.clone();
    let allow_debug = chain_spec.allow_debug_precompiles();
    let evm_config = ArbEvmConfig::with_allow_debug_precompiles(chain_spec.clone(), allow_debug);

    let in_memory_state: CanonicalInMemoryState<ArbPrimitives> =
        ctx.provider().canonical_in_memory_state();

    let genesis_block_number = chain_spec.nitro_genesis_block_number();

    let flush_interval = std::env::var("ARB_FLUSH_INTERVAL")
        .ok()
        .and_then(|v| v.parse().ok())
        .unwrap_or(flush::DEFAULT_FLUSH_INTERVAL);
    let cross_block_cache_size = ctx.config().engine.tree_config().cross_block_cache_size();

    let head = ctx
        .provider()
        .sealed_header_by_number_or_tag(BlockNumberOrTag::Latest)?
        .ok_or(ProviderError::BestBlockNotFound)?;
    let overlay_manager = launcher::overlay_manager()
        .cloned()
        .ok_or_else(|| eyre::eyre!("overlay manager is not initialized"))?;

    let (block_producer, progress_counters) = ArbBlockProducer::new(
        ctx.provider().clone(),
        chain_spec,
        evm_config,
        in_memory_state,
        overlay_manager,
        flush_interval,
        cross_block_cache_size,
        head.num_hash(),
        &ctx.config().engine.tree_config(),
    );

    ctx.node()
        .task_executor()
        .spawn_task(run_progress_reporter(progress_counters));

    let block_producer = Arc::new(block_producer);
    block_producer.spawn_producer_task(ctx.node().task_executor())?;
    register_shutdown_flush({
        let block_producer = Arc::clone(&block_producer);
        Arc::new(move || {
            let block_producer = Arc::clone(&block_producer);
            Box::pin(async move {
                block_producer
                    .flush_for_shutdown()
                    .await
                    .map_err(|err| err.to_string())
            })
        })
    })
    .map_err(eyre::Report::msg)?;

    let nitro_exec =
        NitroExecutionHandler::new(ctx.provider().clone(), block_producer, genesis_block_number);
    let nitro_rpc = nitro_exec.into_rpc();
    ctx.modules.merge_configured(nitro_rpc.clone())?;
    ctx.auth_module.merge_auth_methods(nitro_rpc)?;

    Ok(())
}

/// Builder for the Arbitrum consensus component.
#[derive(Debug, Default, Clone, Copy)]
pub struct ArbConsensusBuilder;

impl<N> ConsensusBuilder<N> for ArbConsensusBuilder
where
    N: FullNodeTypes<Types: NodeTypes<ChainSpec = ArbChainSpec, Primitives = ArbPrimitives>>,
{
    type Consensus = Arc<ArbConsensus<ArbChainSpec>>;

    async fn build_consensus(self, ctx: &BuilderContext<N>) -> eyre::Result<Self::Consensus> {
        Ok(Arc::new(ArbConsensus::new(ctx.chain_spec())))
    }
}
