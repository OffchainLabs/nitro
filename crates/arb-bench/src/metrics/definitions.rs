// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! How each recorded metric is produced from the node's series, from `bench/metrics/<stage>.json`.

use std::path::Path;

use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MetricDefinitions {
    pub threshold: f64,
    pub metrics: Vec<MetricDefinition>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum MetricDefinition {
    Series {
        name: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        threshold: Option<f64>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        unit: Option<String>,
    },
    Histogram {
        name: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        threshold: Option<f64>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        unit: Option<String>,
    },
    Rate {
        name: String,
        counter: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        threshold: Option<f64>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        unit: Option<String>,
    },
}

impl MetricDefinition {
    fn produces(&self, metric: &str) -> bool {
        match self {
            Self::Series { name, .. } | Self::Rate { name, .. } => name == metric,
            Self::Histogram { name, .. } => metric.strip_suffix("_mean") == Some(name.as_str()),
        }
    }

    fn threshold(&self) -> Option<f64> {
        match self {
            Self::Series { threshold, .. }
            | Self::Histogram { threshold, .. }
            | Self::Rate { threshold, .. } => *threshold,
        }
    }

    fn unit(&self) -> Option<&str> {
        match self {
            Self::Series { unit, .. } | Self::Histogram { unit, .. } | Self::Rate { unit, .. } => {
                unit.as_deref()
            }
        }
    }
}

impl MetricDefinitions {
    pub fn from_path(path: &Path) -> eyre::Result<Self> {
        let bytes = std::fs::read(path)
            .map_err(|e| eyre::eyre!("read metric definitions {}: {e}", path.display()))?;
        serde_json::from_slice(&bytes)
            .map_err(|e| eyre::eyre!("parse metric definitions {}: {e}", path.display()))
    }

    pub fn threshold(&self, metric: &str) -> f64 {
        self.metrics
            .iter()
            .find(|definition| definition.produces(metric))
            .and_then(MetricDefinition::threshold)
            .unwrap_or(self.threshold)
    }

    pub fn unit(&self, metric: &str) -> Option<&str> {
        self.metrics
            .iter()
            .find(|definition| definition.produces(metric))
            .and_then(MetricDefinition::unit)
    }
}

#[cfg(test)]
mod tests {
    use serde_json::{from_value, json};

    use super::*;

    #[test]
    fn threshold_and_unit_by_recorded_metric_name() {
        let definitions: MetricDefinitions = from_value(json!({
            "threshold": 0.1,
            "metrics": [
                { "kind": "series", "name": "rss" },
                { "kind": "histogram", "name": "flush", "threshold": 0.25, "unit": "s" },
                { "kind": "rate", "name": "gas_per_second", "counter": "gas", "threshold": 0.05 }
            ]
        }))
        .unwrap();
        assert_eq!(definitions.threshold("rss"), 0.1);
        assert_eq!(definitions.threshold("unknown"), 0.1);
        assert_eq!(definitions.threshold("gas_per_second"), 0.05);
        assert_eq!(definitions.threshold("flush_mean"), 0.25);
        assert_eq!(definitions.unit("flush_mean"), Some("s"));
        assert_eq!(definitions.unit("rss"), None);
    }
}
