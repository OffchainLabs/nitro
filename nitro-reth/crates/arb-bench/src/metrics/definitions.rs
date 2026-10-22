// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! How each recorded metric is produced from the node's series, from `bench/metrics/<stage>.json`.

use std::path::Path;

use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MetricDefinitions {
    pub metrics: Vec<MetricDefinition>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum MetricDefinition {
    Series { name: String },
    Histogram { name: String },
    Rate { name: String, counter: String },
}

impl MetricDefinitions {
    pub fn from_path(path: &Path) -> eyre::Result<Self> {
        let bytes = std::fs::read(path)
            .map_err(|e| eyre::eyre!("read metric definitions {}: {e}", path.display()))?;
        serde_json::from_slice(&bytes)
            .map_err(|e| eyre::eyre!("parse metric definitions {}: {e}", path.display()))
    }
}
