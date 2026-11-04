// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
#![allow(missing_docs)]

/// Stack-probe shim for x86_64. wasmer's vm crate references the LLVM
/// `__rust_probestack` intrinsic that recent `compiler-builtins` no
/// longer exports; defining an empty function here satisfies the linker.
///
/// # Safety
///
/// Defined for the linker only; never called from Rust.
#[cfg(target_arch = "x86_64")]
#[unsafe(no_mangle)]
pub unsafe extern "C" fn __rust_probestack() {}

mod commands;

use std::{ffi::OsString, num::NonZeroU32, time::Duration};

use arb_node::{
    ArbNode,
    args::RollupArgs,
    chainspec::{ArbChainSpecParser, ensure_resolved},
    cli_components,
    genesis::resolve_chain_spec,
    launcher::ArbEngineLauncher,
};
use clap::Parser;
use commands::{ClassicImportCommand, UnwindCommand};
use eyre::eyre;
use reth::{
    CliRunner,
    args::DefaultEngineValues,
    cli::{Cli, Commands},
    prometheus_exporter::try_install_prometheus_recorder_with_builder,
};
use reth_chainspec::EthChainSpec;
use reth_cli_runner::CliRunnerConfig;
use reth_node_metrics::PrometheusBuilder;
use reth_tasks::{RayonConfig, RuntimeConfig};
use reth_tracing::{RethTracer, Tracer};
use tracing::{info, warn};

const NODE_GRACEFUL_SHUTDOWN_TIMEOUT: Duration = Duration::from_secs(5 * 60);
const METRICS_SUMMARY_BUCKET_COUNT: NonZeroU32 = NonZeroU32::new(3).unwrap();
const DEFAULT_STORAGE_PROOF_WORKERS: usize = 4;
const DEFAULT_ACCOUNT_PROOF_WORKERS: usize = 4;

fn main() {
    reth_cli_util::sigsegv_handler::install();

    if std::env::var_os("RUST_BACKTRACE").is_none() {
        // SAFETY: process startup, no other threads have been spawned, so
        // no concurrent readers of the environment exist (Rust 2024
        // unsafe set_var contract).
        unsafe { std::env::set_var("RUST_BACKTRACE", "1") };
    }

    if let Err(err) = run() {
        eprintln!("Error: {err:?}");
        std::process::exit(1);
    }
}

fn install_metrics_recorder(window: Duration) -> eyre::Result<()> {
    let builder = PrometheusBuilder::new()
        .set_bucket_duration(window / METRICS_SUMMARY_BUCKET_COUNT.get())?
        .set_bucket_count(METRICS_SUMMARY_BUCKET_COUNT);
    try_install_prometheus_recorder_with_builder(builder)?;
    Ok(())
}

fn run() -> eyre::Result<()> {
    if let Some(arguments) = stage_unwind_arguments(std::env::args_os().collect()) {
        return run_stage_unwind(arguments);
    }

    if let Some(sub @ ("classic-import" | "re-execute" | "repair")) =
        std::env::args().nth(1).as_deref()
    {
        return run_offline(sub);
    }

    DefaultEngineValues::default()
        .with_num_state_masking_blocks(0)
        .with_storage_worker_count(Some(DEFAULT_STORAGE_PROOF_WORKERS))
        .with_account_worker_count(Some(DEFAULT_ACCOUNT_PROOF_WORKERS))
        .try_init()
        .map_err(|_| eyre!("engine defaults already initialized"))?;
    let mut cli = Cli::<ArbChainSpecParser, RollupArgs>::parse();
    let (runner, resolution) = if let Commands::Node(command) = &mut cli.command {
        if let Some(secs) = command.ext.metrics_summary_window {
            install_metrics_recorder(Duration::from_secs(secs))?;
        }
        let runtime_config = RuntimeConfig::default().with_rayon(RayonConfig {
            reserved_cpu_cores: command.engine.reserved_cpu_cores,
            proof_storage_worker_threads: command.engine.storage_worker_count,
            proof_account_worker_threads: command.engine.account_worker_count,
            prewarming_threads: command.engine.prewarming_threads,
            ..Default::default()
        });
        let runtime_config = match command.engine.cpu_cores {
            Some(cpu_cores) => runtime_config.with_cpu_cores(cpu_cores),
            None => runtime_config,
        };
        let runner = CliRunner::try_with_runtime_config(runtime_config)?.with_config(
            CliRunnerConfig::default()
                .with_graceful_shutdown_timeout(NODE_GRACEFUL_SHUTDOWN_TIMEOUT),
        );
        let data_dir = command
            .datadir
            .clone()
            .resolve_datadir(command.chain.chain());
        let resolution = runner.block_on(resolve_chain_spec(
            &command.chain,
            &command.ext,
            &data_dir,
            command.db.database_args(),
            runner.runtime(),
        ))?;
        command.chain = resolution.chain_spec.clone();
        (Some(runner), Some(resolution))
    } else {
        ensure_non_node_chain_is_resolved(&cli)?;
        (None, None)
    };

    let mut app = cli.configure();
    if let Some(runner) = runner {
        app.set_runner(runner);
    }
    app.run_with_components::<ArbNode>(cli_components, async move |builder, rollup_args| {
        if let Some(resolution) = resolution {
            info!(target: "reth::cli", source = %resolution.source, "Resolved chain genesis");
            if resolution.ignored_genesis_file {
                warn!(target: "reth::cli", "Ignoring --genesis because the database is already initialized");
            }
        }
        info!(target: "reth::cli", "Launching arb-reth node");
        let node = builder.node(ArbNode::new(rollup_args));
        let engine_tree_config = node.config().engine.tree_config();
        let launcher = ArbEngineLauncher::new(
            node.task_executor().clone(),
            node.config().datadir(),
            engine_tree_config,
        );
        let handle = node.launch_with(launcher).await?;
        handle.wait_for_node_exit().await
    })
}

fn stage_unwind_arguments(mut arguments: Vec<OsString>) -> Option<Vec<OsString>> {
    let position = arguments
        .windows(2)
        .position(|pair| pair[0] == "stage" && pair[1] == "unwind")?;
    arguments.drain(position..position + 2);
    Some(arguments)
}

fn run_stage_unwind(arguments: Vec<OsString>) -> eyre::Result<()> {
    let mut command = UnwindCommand::parse_from(arguments);
    let runner = CliRunner::try_default_runtime()?;
    let _guard = command.init_tracing(&runner)?;
    let runtime = runner.runtime();
    runner.run_until_ctrl_c(command.execute(runtime))
}

fn ensure_non_node_chain_is_resolved(
    cli: &Cli<ArbChainSpecParser, RollupArgs>,
) -> eyre::Result<()> {
    if let Some(chain_spec) = cli.command.chain_spec() {
        ensure_resolved(
            chain_spec,
            "can only be used by the node command with --genesis",
        )?;
    }
    Ok(())
}

fn run_offline(sub: &str) -> eyre::Result<()> {
    // Strip the subcommand token before clap parses the flags-only struct.
    let arguments: Vec<_> = std::env::args_os()
        .take(1)
        .chain(std::env::args_os().skip(2))
        .collect();

    let _guard = RethTracer::new().init().unwrap_or_else(|err| {
        eprintln!("Failed to initialize tracing: {err:?}");
        Default::default()
    });

    let runner = CliRunner::try_default_runtime()?;
    let runtime = runner.runtime();

    match sub {
        "classic-import" => {
            let cmd = ClassicImportCommand::parse_from(arguments);
            runner.run_until_ctrl_c(cmd.execute(runtime))
        }
        "re-execute" => {
            let cmd = commands::re_execute::Command::<ArbChainSpecParser>::parse_from(arguments);
            ensure_offline_chain_is_resolved(cmd.chain_spec(), "re-execute")?;
            runner.run_until_ctrl_c(cmd.execute::<ArbNode>(cli_components, runtime))
        }
        "repair" => {
            let cmd = commands::repair::Command::<ArbChainSpecParser>::parse_from(arguments);
            ensure_offline_chain_is_resolved(cmd.chain_spec(), "repair")?;
            runner.run_until_ctrl_c(cmd.execute::<ArbNode>(cli_components, runtime))
        }
        _ => unreachable!("dispatched only for known offline subcommands"),
    }
}

fn ensure_offline_chain_is_resolved(
    chain_spec: &arb_node::chainspec::ArbChainSpec,
    command: &str,
) -> eyre::Result<()> {
    ensure_resolved(
        chain_spec,
        &format!("cannot be used by {command}; provide embedded genesis"),
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn unresolved_chain_info_is_rejected_before_non_node_commands_run() {
        let chain_info = r#"{"chain-config":{"chainId":4663,"arbitrum":{"EnableArbOS":true,"InitialArbOSVersion":32,"InitialChainOwner":"0x0000000000000000000000000000000000000000"}}}"#;
        let cli = Cli::<ArbChainSpecParser, RollupArgs>::try_parse_from([
            "arb-reth",
            "dump-genesis",
            "--chain",
            chain_info,
        ])
        .expect("parse CLI");

        let error = ensure_non_node_chain_is_resolved(&cli)
            .expect_err("unresolved chain-info must not reach reth");
        assert!(error.to_string().contains("without embedded genesis"));
    }

    #[test]
    fn stage_unwind_is_found_after_global_flags() {
        let chain_info = r#"{"chain-config":{"chainId":4663,"arbitrum":{"EnableArbOS":true,"InitialArbOSVersion":32,"InitialChainOwner":"0x0000000000000000000000000000000000000000"}}}"#;
        let arguments = stage_unwind_arguments(
            [
                "arb-reth",
                "-vvv",
                "--log.file.directory",
                "logs",
                "stage",
                "unwind",
                "--chain",
                chain_info,
                "to-block",
                "100",
            ]
            .map(OsString::from)
            .to_vec(),
        )
        .expect("stage unwind after global flags");

        assert_eq!(
            arguments,
            [
                "arb-reth",
                "-vvv",
                "--log.file.directory",
                "logs",
                "--chain",
                chain_info,
                "to-block",
                "100"
            ]
            .map(OsString::from)
        );
        UnwindCommand::try_parse_from(arguments).expect("parse stage unwind with global flags");
        assert!(
            stage_unwind_arguments(["arb-reth", "stage", "drop"].map(OsString::from).to_vec())
                .is_none()
        );
    }
}
