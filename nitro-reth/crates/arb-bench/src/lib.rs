// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Performance benchmarking framework for arbreth.

pub mod capture;
pub mod compare;
pub mod corpus;
pub mod metrics;
pub mod record;
pub mod report;
pub mod runner;
pub mod stage;

pub use corpus::manifest::{Manifest, MessageSource, RegressionSpec, ScaleTier, WorkloadCategory};
pub use metrics::{BlockMetric, RunResult, SummaryMetrics, rolling::WindowMetric};
pub use report::compare::{BootstrapDelta, ComparisonReport, Verdict};
pub use runner::{
    abba::{AbbaConfig, AbbaResult, PairedSample},
    in_process::InProcessRunner,
};
