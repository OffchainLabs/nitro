// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Synthetic load: generated blocks fed to a fresh `arb-reth`.

use std::path::{Path, PathBuf};

use eyre::WrapErr;

use crate::{
    record::{BenchStage, StageRun},
    runner::{
        RunnerConfig, Workload,
        bench::{BenchConfig, Repetition, run_bench},
        subprocess::{METRICS_PORT, SubprocessConfig, SubprocessRunner},
    },
};

pub struct SyntheticStage {
    pub workload: Workload,
    pub genesis: PathBuf,
}

impl SyntheticStage {
    pub fn run(&self, config: &BenchConfig) -> eyre::Result<StageRun> {
        let genesis = std::fs::read(&self.genesis)
            .wrap_err_with(|| format!("read genesis {}", self.genesis.display()))?;
        let stage = BenchStage::Synthetic {
            corpus: self.workload.manifest_name.clone(),
            digest: self.workload.digest(&genesis),
        };
        let definitions = stage.metric_definitions()?;
        let subprocess = |data_dir: &Path| {
            let mut subprocess = SubprocessConfig::new(
                config.arbreth_binary.clone(),
                self.genesis.clone(),
                data_dir.to_path_buf(),
            );
            subprocess.metrics_port = Some(METRICS_PORT);
            subprocess.arbos_version = Some(self.workload.arbos_version);
            subprocess
        };
        let mut command = subprocess(&config.work_dir);
        command.genesis = config.work_dir.join("genesis.json");
        let command = command.command_line();
        let result = run_bench(config, &definitions, |data_dir| {
            let result = SubprocessRunner::new(RunnerConfig::default(), subprocess(data_dir))
                .run(self.workload.clone())?;
            Ok(Repetition {
                node_metrics: result.node_metrics,
                seconds: result.summary.total_wall_clock_ns as f64 / 1e9,
            })
        })?;
        Ok(StageRun {
            stage,
            command,
            result,
        })
    }
}
