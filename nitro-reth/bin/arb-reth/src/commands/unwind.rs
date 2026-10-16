// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use alloy_eips::BlockHashOrNumber;
use alloy_primitives::B256;
use arb_node::{
    ArbNode, args::RollupArgs, chainspec::ArbChainSpecParser, cli_components,
    genesis::resolve_chain_spec_at,
};
use clap::{Parser, Subcommand};
use reth::{
    CliRunner,
    args::{LogArgs, OtlpInitStatus, OtlpLogsStatus, TraceArgs},
};
use reth_chainspec::{ChainSpecProvider, EthChainSpec};
use reth_cli_commands::common::{AccessRights, Environment, EnvironmentArgs};
use reth_consensus::noop::NoopConsensus;
use reth_downloaders::{bodies::noop::NoopBodiesDownloader, headers::noop::NoopHeaderDownloader};
use reth_exex::ExExManagerHandle;
use reth_provider::BlockNumReader;
use reth_stages::{
    ExecutionStageThresholds, Pipeline, StageId, StageSet,
    sets::{DefaultStages, OfflineStages},
    stages::ExecutionStage,
};
use reth_static_file::StaticFileProducer;
use reth_tracing::{FileWorkerGuard, Layers};
use tokio::sync::watch;
use tracing::{info, warn};

#[derive(Debug, Parser)]
#[command(
    bin_name = "arb-reth stage unwind",
    about = "Unwind the database to an earlier block"
)]
pub struct UnwindCommand {
    #[command(flatten)]
    env: EnvironmentArgs<ArbChainSpecParser>,

    #[command(flatten)]
    logs: LogArgs,

    #[command(flatten)]
    traces: TraceArgs,

    #[command(subcommand)]
    command: Subcommands,

    /// Unwind all stages except headers, bodies, and sender recovery.
    #[arg(long)]
    offline: bool,
}

impl UnwindCommand {
    pub fn init_tracing(&mut self, runner: &CliRunner) -> eyre::Result<Option<FileWorkerGuard>> {
        self.logs.log_file_directory = self
            .logs
            .log_file_directory
            .join(self.env.chain.chain().to_string());
        let mut layers = Layers::new();
        let otlp_status = runner.block_on(self.traces.init_otlp_tracing(&mut layers))?;
        let otlp_logs_status = runner.block_on(self.traces.init_otlp_logs(&mut layers))?;
        let file_guard = self.logs.init_tracing_with_layers(layers, false)?;

        match otlp_status {
            OtlpInitStatus::Started(endpoint) => {
                info!(target: "reth::cli", "Started OTLP {:?} tracing export to {endpoint}", self.traces.protocol);
            }
            OtlpInitStatus::NoFeature => {
                warn!(target: "reth::cli", "Provided OTLP tracing arguments do not have effect, compile with the `otlp` feature");
            }
            OtlpInitStatus::Disabled => {}
        }
        match otlp_logs_status {
            OtlpLogsStatus::Started(endpoint) => {
                info!(target: "reth::cli", "Started OTLP {:?} logs export to {endpoint}", self.traces.protocol);
            }
            OtlpLogsStatus::NoFeature => {
                warn!(target: "reth::cli", "Provided OTLP logs arguments do not have effect, compile with the `otlp-logs` feature");
            }
            OtlpLogsStatus::Disabled => {}
        }

        Ok(file_guard)
    }

    pub async fn execute(mut self, runtime: reth_tasks::Runtime) -> eyre::Result<()> {
        let data_dir = self
            .env
            .datadir
            .clone()
            .resolve_datadir(self.env.chain.chain());
        let resolution = resolve_chain_spec_at(
            &self.env.chain,
            &RollupArgs::default(),
            &data_dir,
            self.env.db.database_args(),
            runtime.clone(),
            |provider| {
                if self.offline {
                    Ok(provider.best_block_number()?)
                } else {
                    self.command.unwind_target(provider)
                }
            },
        )
        .await?;
        self.env.chain = resolution.chain_spec;
        info!(target: "reth::cli", source = %resolution.source, "Resolved chain genesis");

        let Environment {
            provider_factory,
            config,
            ..
        } = self.env.init::<ArbNode>(AccessRights::RW, runtime)?;
        let target = self.command.unwind_target(&provider_factory.provider()?)?;
        let (evm_config, _) = cli_components(provider_factory.chain_spec());

        if self.offline {
            info!(target: "reth::cli", "Performing an unwind for offline-only data");
        }

        let highest_static_file_block = provider_factory.provider()?.last_block_number()?;
        info!(target: "reth::cli", ?target, ?highest_static_file_block, prune_config = ?config.prune, "Executing a pipeline unwind");

        let stage_config = &config.stages;
        let prune_modes = config.prune.segments.clone();
        let (tip_tx, tip_rx) = watch::channel(B256::ZERO);
        let builder = if self.offline {
            Pipeline::builder().add_stages(
                OfflineStages::new(
                    evm_config,
                    NoopConsensus::arc(),
                    config.stages,
                    prune_modes.clone(),
                )
                .builder()
                .disable(StageId::SenderRecovery),
            )
        } else {
            Pipeline::builder().with_tip_sender(tip_tx).add_stages(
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
        };
        let mut pipeline = builder.build(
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
    #[command(name = "number-of-blocks", alias = "num-blocks")]
    NumberOfBlocks { amount: u64 },
}

impl Subcommands {
    fn unwind_target(&self, provider: &dyn BlockNumReader) -> eyre::Result<u64> {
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

    #[test]
    fn parses_upstream_flags() {
        let chain_info = r#"{"chain-config":{"chainId":4663,"arbitrum":{"EnableArbOS":true,"InitialArbOSVersion":32,"InitialChainOwner":"0x0000000000000000000000000000000000000000"}}}"#;
        let command = UnwindCommand::parse_from([
            "arb-reth",
            "--chain",
            chain_info,
            "--offline",
            "--log.file.max-files",
            "0",
            "--tracing-otlp=http://localhost:4318/v1/traces",
            "num-blocks",
            "100",
        ]);

        assert!(command.offline);
        assert_eq!(command.logs.log_file_max_files, Some(0));
        assert_eq!(
            command.traces.otlp.as_ref().map(|url| url.as_str()),
            Some("http://localhost:4318/v1/traces")
        );
        assert_eq!(command.command, Subcommands::NumberOfBlocks { amount: 100 });

        let command = UnwindCommand::parse_from([
            "arb-reth",
            "--chain",
            chain_info,
            "number-of-blocks",
            "100",
        ]);

        assert!(!command.offline);
        assert_eq!(command.command, Subcommands::NumberOfBlocks { amount: 100 });
    }
}
