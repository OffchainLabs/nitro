// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Two bench records side by side: stages matched by their inputs, metrics by name.

use std::collections::BTreeMap;

use serde::Serialize;

use crate::{
    record::{BenchStage, Provenance},
    runner::bench::MetricStatistic,
};

pub const COMPARISON_VERSION: u32 = 1;

#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct BenchComparison {
    pub version: u32,
    pub first: Provenance,
    pub second: Provenance,
    pub stages: Vec<StageComparison>,
}

/// A changed digest shows as `OnlyInFirst` plus `OnlyInSecond` with the same corpus.
#[derive(Debug, Clone, PartialEq, Serialize)]
#[serde(tag = "result", rename_all = "snake_case")]
pub enum StageComparison {
    OnlyInFirst {
        #[serde(flatten)]
        stage: BenchStage,
    },
    OnlyInSecond {
        #[serde(flatten)]
        stage: BenchStage,
    },
    Compared {
        #[serde(flatten)]
        stage: BenchStage,
        first_repetitions: usize,
        second_repetitions: usize,
        first_command: String,
        second_command: String,
        metrics: BTreeMap<String, MetricComparison>,
    },
}

#[derive(Debug, Clone, PartialEq, Serialize)]
#[serde(tag = "result", rename_all = "snake_case")]
pub enum MetricComparison {
    OnlyInFirst {
        statistic: MetricStatistic,
    },
    OnlyInSecond {
        statistic: MetricStatistic,
    },
    Compared {
        first: MetricStatistic,
        second: MetricStatistic,
    },
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn comparison_serializes_to_json() {
        let provenance = |commit: &str| Provenance {
            commit: commit.into(),
            setup: "local".into(),
            date: "2026-10-27T10:00:00Z".into(),
        };
        let stage = |digest: &str| BenchStage::Synthetic {
            corpus: "synthetic/mega-block/short".into(),
            digest: digest.into(),
        };
        let statistic = |median: f64| MetricStatistic {
            median,
            min: median,
            max: median,
        };
        let comparison = BenchComparison {
            version: COMPARISON_VERSION,
            first: provenance("abc"),
            second: provenance("def"),
            stages: vec![
                StageComparison::Compared {
                    stage: stage("keccak256:1"),
                    first_repetitions: 2,
                    second_repetitions: 1,
                    first_command: "arb-reth node".into(),
                    second_command: "arb-reth node".into(),
                    metrics: BTreeMap::from([
                        (
                            "gas_per_second".to_string(),
                            MetricComparison::Compared {
                                first: statistic(3.0),
                                second: statistic(6.0),
                            },
                        ),
                        (
                            "stall_seconds".to_string(),
                            MetricComparison::OnlyInFirst {
                                statistic: statistic(0.0),
                            },
                        ),
                    ]),
                },
                StageComparison::OnlyInSecond {
                    stage: stage("keccak256:2"),
                },
            ],
        };
        let expected = serde_json::json!({
            "version": 1,
            "first": { "commit": "abc", "setup": "local", "date": "2026-10-27T10:00:00Z" },
            "second": { "commit": "def", "setup": "local", "date": "2026-10-27T10:00:00Z" },
            "stages": [
                {
                    "result": "compared",
                    "stage": "synthetic", "corpus": "synthetic/mega-block/short", "digest": "keccak256:1",
                    "first_repetitions": 2, "second_repetitions": 1,
                    "first_command": "arb-reth node", "second_command": "arb-reth node",
                    "metrics": {
                        "gas_per_second": {
                            "result": "compared",
                            "first": { "median": 3.0, "min": 3.0, "max": 3.0 },
                            "second": { "median": 6.0, "min": 6.0, "max": 6.0 }
                        },
                        "stall_seconds": {
                            "result": "only_in_first",
                            "statistic": { "median": 0.0, "min": 0.0, "max": 0.0 }
                        }
                    }
                },
                { "result": "only_in_second", "stage": "synthetic", "corpus": "synthetic/mega-block/short", "digest": "keccak256:2" }
            ]
        });
        assert_eq!(serde_json::to_value(&comparison).unwrap(), expected);
    }
}
