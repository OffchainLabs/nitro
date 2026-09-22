// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use clap::Args;

/// Arbitrum rollup-specific CLI arguments.
#[derive(Debug, Clone, Default, Args)]
#[command(next_help_heading = "Rollup")]
pub struct RollupArgs {
    /// Enable sequencer mode.
    #[arg(long = "rollup.sequencer", default_value_t = false)]
    pub sequencer: bool,
}
