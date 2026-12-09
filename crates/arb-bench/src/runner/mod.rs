// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
pub mod abba;
pub mod bench;
pub mod in_process;
pub mod subprocess;
pub mod workload;

use serde::{Deserialize, Serialize};
pub use workload::{BlockInput, DeployedContract, PrewarmAlloc, Workload};

use crate::metrics::RunResult;

pub trait BenchRunner {
    fn execute(&mut self, workload: Workload) -> eyre::Result<RunResult>;
}

impl BenchRunner for in_process::InProcessRunner {
    fn execute(&mut self, workload: Workload) -> eyre::Result<RunResult> {
        self.run(workload)
    }
}

impl BenchRunner for subprocess::SubprocessRunner {
    fn execute(&mut self, workload: Workload) -> eyre::Result<RunResult> {
        self.run(workload)
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RunnerConfig {
    pub rolling_window_blocks: usize,
    pub abort_on_block_error: bool,
}

impl Default for RunnerConfig {
    fn default() -> Self {
        Self {
            rolling_window_blocks: 500,
            abort_on_block_error: false,
        }
    }
}
