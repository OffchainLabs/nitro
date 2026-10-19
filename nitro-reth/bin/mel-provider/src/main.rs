// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Serves `mel_*`, recording MEL proof data from a parent chain node.

use std::{net::SocketAddr, time::Duration};

use clap::Parser;
use tracing::info;

/// How long one recording may wait on the parent chain: nitro's default
/// parent chain connection timeout.
const PARENT_CHAIN_TIMEOUT: Duration = Duration::from_secs(60);

#[derive(Debug, Parser)]
struct Args {
    /// Parent chain HTTP(S) RPC endpoint to record proof data from.
    #[arg(long)]
    parent_chain_rpc_url: String,

    /// Address to serve the `mel` namespace on.
    #[arg(long, default_value = "127.0.0.1:8549")]
    rpc_addr: SocketAddr,
}

#[tokio::main]
async fn main() -> eyre::Result<()> {
    tracing_subscriber::fmt()
        .with_env_filter(
            tracing_subscriber::EnvFilter::try_from_default_env().unwrap_or_else(|_| "info".into()),
        )
        .init();
    let args = Args::parse();

    let (addr, handle) = mel_provider::serve(
        &args.parent_chain_rpc_url,
        args.rpc_addr,
        PARENT_CHAIN_TIMEOUT,
    )
    .await?;
    info!(%addr, "serving mel");

    tokio::signal::ctrl_c().await?;
    info!("received ctrl-c, shutting down");
    handle.stop()?;
    handle.stopped().await;
    Ok(())
}
