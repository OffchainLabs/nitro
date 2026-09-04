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

use arb_node::{
    ArbNode, args::RollupArgs, chainspec::ArbChainSpecParser, cli_components,
    genesis::resolve_chain_spec, launcher::ArbEngineLauncher,
};
use clap::Parser;
use reth::{
    CliRunner,
    cli::{Cli, Commands},
};
use reth_tracing::{RethTracer, Tracer};
use tracing::info;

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

fn run() -> eyre::Result<()> {
    if let Some(sub @ ("re-execute" | "repair")) = std::env::args().nth(1).as_deref() {
        return run_offline(sub);
    }

    let mut cli = Cli::<ArbChainSpecParser, RollupArgs>::parse();
    if let Commands::Node(command) = &mut cli.command {
        command.chain = resolve_chain_spec(&command.chain, &command.ext)?;
    } else {
        ensure_non_node_chain_is_resolved(&cli)?;
    }

    cli.run_with_components::<ArbNode>(cli_components, async move |builder, rollup_args| {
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

fn ensure_non_node_chain_is_resolved(
    cli: &Cli<ArbChainSpecParser, RollupArgs>,
) -> eyre::Result<()> {
    eyre::ensure!(
        !cli.command
            .chain_spec()
            .is_some_and(|spec| spec.is_pending()),
        "chain-info without embedded genesis can only be used by the node command with --genesis"
    );
    Ok(())
}

fn run_offline(sub: &str) -> eyre::Result<()> {
    // Strip the subcommand token before clap parses the flags-only struct.
    let mut args = std::env::args_os();
    let bin = args.next().unwrap_or_default();
    let _ = args.next();
    let argv: Vec<_> = std::iter::once(bin).chain(args).collect();

    let _guard = RethTracer::new().init().ok().flatten();

    let runner = CliRunner::try_default_runtime()?;
    let runtime = runner.runtime();

    match sub {
        "re-execute" => {
            let cmd = commands::re_execute::Command::<ArbChainSpecParser>::parse_from(argv);
            ensure_offline_chain_is_resolved(cmd.chain_spec(), "re-execute")?;
            runner.run_until_ctrl_c(cmd.execute::<ArbNode>(cli_components, runtime))
        }
        "repair" => {
            let cmd = commands::repair::Command::<ArbChainSpecParser>::parse_from(argv);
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
    eyre::ensure!(
        !chain_spec.is_pending(),
        "chain-info without embedded genesis cannot be used by {command}; provide embedded genesis"
    );
    Ok(())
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
}
