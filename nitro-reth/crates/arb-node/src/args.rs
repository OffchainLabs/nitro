// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::path::PathBuf;

use clap::Args;

/// Arbitrum rollup-specific CLI arguments.
#[derive(Debug, Clone, Default, Args)]
#[command(next_help_heading = "Rollup")]
pub struct RollupArgs {
    /// Enable sequencer mode.
    #[arg(long = "rollup.sequencer", default_value_t = false)]
    pub sequencer: bool,

    /// Path to a Nitro genesis JSON file used to initialize chain state.
    #[arg(long = "genesis", value_name = "PATH")]
    pub genesis: Option<PathBuf>,

    /// Parent chain RPC URL. Also used to fetch the initialization message when the
    /// chain-info has no genesis.
    #[arg(long = "parent-chain-url", value_name = "URL")]
    pub parent_chain_url: Option<String>,

    /// Rolling window for histogram quantiles on the metrics endpoint, in seconds (reth default 60).
    #[arg(long = "metrics-summary-window", value_name = "SECONDS")]
    pub metrics_summary_window: Option<u64>,
}
