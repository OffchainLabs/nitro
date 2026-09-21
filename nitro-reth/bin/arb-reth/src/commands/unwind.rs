// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use alloy_eips::BlockHashOrNumber;
use alloy_primitives::B256;
use arb_node::{
    ArbNode, args::RollupArgs, chainspec::ArbChainSpecParser, cli_components,
    genesis::resolve_chain_spec,
};
use clap::{Parser, Subcommand};
use reth_chainspec::{ChainSpecProvider, EthChainSpec};
use reth_cli_commands::common::{AccessRights, Environment, EnvironmentArgs};
use reth_consensus::noop::NoopConsensus;
use reth_db::DatabaseEnv;
use reth_downloaders::{bodies::noop::NoopBodiesDownloader, headers::noop::NoopHeaderDownloader};
use reth_exex::ExExManagerHandle;
use reth_provider::{BlockNumReader, ProviderFactory, providers::ProviderNodeTypes};
use reth_stages::{
    ExecutionStageThresholds, Pipeline, StageSet, sets::DefaultStages, stages::ExecutionStage,
};
use reth_static_file::StaticFileProducer;
use tokio::sync::watch;
use tracing::info;

#[derive(Debug, Parser)]
#[command(
    bin_name = "arb-reth stage unwind",
    about = "Unwind the database to an earlier block"
)]
pub struct UnwindCommand {
    #[command(flatten)]
    env: EnvironmentArgs<ArbChainSpecParser>,

    #[command(subcommand)]
    command: Subcommands,
}

impl UnwindCommand {
    pub async fn execute(mut self, runtime: reth_tasks::Runtime) -> eyre::Result<()> {
        let data_dir = self
            .env
            .datadir
            .clone()
            .resolve_datadir(self.env.chain.chain());
        let resolution = resolve_chain_spec(
            &self.env.chain,
            &RollupArgs::default(),
            &data_dir,
            self.env.db.database_args(),
            runtime.clone(),
        )
        .await?;
        self.env.chain = resolution.chain_spec;
        info!(target: "reth::cli", source = %resolution.source, "Resolved chain genesis");

        let Environment {
            provider_factory,
            config,
            ..
        } = self.env.init::<ArbNode>(AccessRights::RW, runtime)?;
        let target = self.command.unwind_target(&provider_factory)?;
        let (evm_config, _) = cli_components(provider_factory.chain_spec());

        let highest_static_file_block = provider_factory.provider()?.last_block_number()?;
        info!(target: "reth::cli", ?target, ?highest_static_file_block, prune_config = ?config.prune, "Executing a pipeline unwind");

        let stage_config = &config.stages;
        let prune_modes = config.prune.segments.clone();
        let (tip_tx, tip_rx) = watch::channel(B256::ZERO);
        let mut pipeline = Pipeline::builder()
            .with_tip_sender(tip_tx)
            .add_stages(
                DefaultStages::new(
                    provider_factory.clone(),
                    tip_rx,
                    NoopConsensus::arc(),
                    NoopHeaderDownloader::default(),
                    NoopBodiesDownloader::default(),
                    evm_config.clone(),
                    stage_config.clone(),
                    prune_modes.clone(),
                    None,
                )
                .set(ExecutionStage::new(
                    evm_config,
                    NoopConsensus::arc(),
                    ExecutionStageThresholds {
                        max_blocks: None,
                        max_changes: None,
                        max_cumulative_gas: None,
                        max_duration: None,
                    },
                    stage_config.execution_external_clean_threshold(),
                    ExExManagerHandle::empty(),
                )),
            )
            .build(
                provider_factory.clone(),
                StaticFileProducer::new(provider_factory, prune_modes),
            );
        pipeline.move_to_static_files()?;
        pipeline.unwind(target, None)?;
        info!(target: "reth::cli", ?target, "Unwound blocks");
        Ok(())
    }
}

#[derive(Debug, PartialEq, Eq, Subcommand)]
enum Subcommands {
    /// Unwind until the target block or hash, retaining the target.
    #[command(name = "to-block")]
    ToBlock { target: BlockHashOrNumber },
    /// Unwind the given number of blocks from the current tip.
    #[command(name = "number-of-blocks")]
    NumberOfBlocks { amount: u64 },
}

impl Subcommands {
    fn unwind_target<N: ProviderNodeTypes<DB = DatabaseEnv>>(
        &self,
        factory: &ProviderFactory<N>,
    ) -> eyre::Result<u64> {
        let provider = factory.provider()?;
        let last = provider.last_block_number()?;
        let target = match self {
            Self::ToBlock { target } => match target {
                BlockHashOrNumber::Hash(hash) => provider
                    .block_number(*hash)?
                    .ok_or_else(|| eyre::eyre!("Block hash not found in database: {hash:?}"))?,
                BlockHashOrNumber::Number(number) => *number,
            },
            Self::NumberOfBlocks { amount } => last.saturating_sub(*amount),
        };
        eyre::ensure!(
            target <= last,
            "Target block number {target} is higher than the latest block number {last}"
        );
        Ok(target)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_pending_chain_info() {
        let chain_info = r#"{"chain-config":{"chainId":4663,"arbitrum":{"EnableArbOS":true,"InitialArbOSVersion":32,"InitialChainOwner":"0x0000000000000000000000000000000000000000"}}}"#;
        let command =
            UnwindCommand::parse_from(["arb-reth", "--chain", chain_info, "to-block", "100"]);

        assert!(command.env.chain.is_pending());
        assert_eq!(
            command.command,
            Subcommands::ToBlock {
                target: BlockHashOrNumber::Number(100)
            }
        );
    }
}
