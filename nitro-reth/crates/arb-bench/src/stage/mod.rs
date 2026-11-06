// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
pub mod historical_replay;
pub mod synthetic;

use std::path::Path;

use crate::{metrics::definitions::MetricDefinitions, record::BenchStage};

pub struct StageDefinitions {
    pub synthetic: MetricDefinitions,
    pub historical_replay: MetricDefinitions,
}

impl StageDefinitions {
    pub fn load() -> eyre::Result<Self> {
        Ok(Self {
            synthetic: MetricDefinitions::from_path(Path::new(synthetic::METRIC_DEFINITIONS))?,
            historical_replay: MetricDefinitions::from_path(Path::new(
                historical_replay::METRIC_DEFINITIONS,
            ))?,
        })
    }

    pub fn of(&self, stage: &BenchStage) -> &MetricDefinitions {
        match stage {
            BenchStage::Synthetic { .. } => &self.synthetic,
            BenchStage::HistoricalReplay { .. } => &self.historical_replay,
        }
    }
}
