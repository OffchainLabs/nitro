// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Two bench records side by side: stages matched by their inputs, metrics by name.

use std::collections::BTreeMap;

use eyre::ensure;
use serde::Serialize;

use crate::{
    record::{BenchRecord, BenchStage, Provenance, StageRun},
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

impl BenchComparison {
    pub fn new(first: &BenchRecord, second: &BenchRecord) -> eyre::Result<Self> {
        ensure!(
            first.provenance.setup == second.provenance.setup,
            "setup differs: {} vs {}",
            first.provenance.setup,
            second.provenance.setup
        );
        ensure!(
            unique_stages(&first.runs),
            "first runs the same stage twice"
        );
        ensure!(
            unique_stages(&second.runs),
            "second runs the same stage twice"
        );
        let matched = first
            .runs
            .iter()
            .map(|run| match find_stage(&second.runs, &run.stage) {
                Some(other) => StageComparison::compared(run, other),
                None => StageComparison::OnlyInFirst {
                    stage: run.stage.clone(),
                },
            });
        let unmatched = second
            .runs
            .iter()
            .filter(|run| find_stage(&first.runs, &run.stage).is_none())
            .map(|run| StageComparison::OnlyInSecond {
                stage: run.stage.clone(),
            });
        let stages: Vec<_> = matched.chain(unmatched).collect();
        ensure!(
            stages
                .iter()
                .any(|stage| matches!(stage, StageComparison::Compared { .. })),
            "no stage in common"
        );
        Ok(Self {
            version: COMPARISON_VERSION,
            first: first.provenance.clone(),
            second: second.provenance.clone(),
            stages,
        })
    }
}

fn find_stage<'a>(runs: &'a [StageRun], stage: &BenchStage) -> Option<&'a StageRun> {
    runs.iter().find(|run| &run.stage == stage)
}

fn unique_stages(runs: &[StageRun]) -> bool {
    runs.iter()
        .enumerate()
        .all(|(i, run)| find_stage(&runs[i + 1..], &run.stage).is_none())
}

impl StageComparison {
    fn compared(first: &StageRun, second: &StageRun) -> Self {
        let matched = first.result.metrics.iter().map(|(name, statistic)| {
            let comparison = match second.result.metrics.get(name) {
                Some(other) => MetricComparison::Compared {
                    first: statistic.clone(),
                    second: other.clone(),
                },
                None => MetricComparison::OnlyInFirst {
                    statistic: statistic.clone(),
                },
            };
            (name.clone(), comparison)
        });
        let unmatched = second
            .result
            .metrics
            .iter()
            .filter(|(name, _)| !first.result.metrics.contains_key(*name))
            .map(|(name, statistic)| {
                let statistic = statistic.clone();
                (name.clone(), MetricComparison::OnlyInSecond { statistic })
            });
        Self::Compared {
            stage: first.stage.clone(),
            first_repetitions: first.result.samples.len(),
            second_repetitions: second.result.samples.len(),
            first_command: first.command.clone(),
            second_command: second.command.clone(),
            metrics: matched.chain(unmatched).collect(),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::runner::bench::BenchResult;

    fn record(setup: &str, runs: Vec<StageRun>) -> BenchRecord {
        BenchRecord::new("abc".into(), setup.into(), runs)
    }

    fn stage(corpus: &str, digest: &str) -> BenchStage {
        BenchStage::Synthetic {
            corpus: corpus.into(),
            digest: digest.into(),
        }
    }

    fn run(corpus: &str, samples: &[&[(&str, f64)]]) -> StageRun {
        let samples = samples
            .iter()
            .map(|sample| sample.iter().map(|(k, v)| (k.to_string(), *v)).collect())
            .collect();
        StageRun {
            stage: stage(corpus, "keccak256:1"),
            command: "arb-reth node".into(),
            result: BenchResult::new(samples),
        }
    }

    #[test]
    fn identical_records_compare_every_metric() {
        let first = record("local", vec![run("x", &[&[("gas", 2.0)], &[("gas", 4.0)]])]);
        let comparison = BenchComparison::new(&first, &first).unwrap();
        let gas = MetricStatistic {
            median: 3.0,
            min: 2.0,
            max: 4.0,
        };
        let expected = StageComparison::Compared {
            stage: stage("x", "keccak256:1"),
            first_repetitions: 2,
            second_repetitions: 2,
            first_command: "arb-reth node".into(),
            second_command: "arb-reth node".into(),
            metrics: BTreeMap::from([(
                "gas".to_string(),
                MetricComparison::Compared {
                    first: gas.clone(),
                    second: gas,
                },
            )]),
        };
        assert_eq!(comparison.version, COMPARISON_VERSION);
        assert_eq!(comparison.first, first.provenance);
        assert_eq!(comparison.stages, vec![expected]);
    }

    #[test]
    fn different_setup_is_refused() {
        let first = record("local", vec![run("x", &[&[("gas", 1.0)]])]);
        let second = record("box", vec![run("x", &[&[("gas", 1.0)]])]);
        let err = BenchComparison::new(&first, &second).unwrap_err();
        assert!(err.to_string().contains("setup differs"), "{err}");
    }

    #[test]
    fn stages_without_an_equal_are_listed_by_side() {
        let first = record(
            "local",
            vec![run("x", &[&[("gas", 1.0)]]), run("y", &[&[("gas", 1.0)]])],
        );
        let mut changed = run("y", &[&[("gas", 1.0)]]);
        changed.stage = stage("y", "keccak256:2");
        let second = record("local", vec![run("x", &[&[("gas", 1.0)]]), changed]);
        let comparison = BenchComparison::new(&first, &second).unwrap();
        assert!(matches!(
            &comparison.stages[0],
            StageComparison::Compared { .. }
        ));
        assert_eq!(
            comparison.stages[1..],
            [
                StageComparison::OnlyInFirst {
                    stage: stage("y", "keccak256:1")
                },
                StageComparison::OnlyInSecond {
                    stage: stage("y", "keccak256:2")
                },
            ]
        );
    }

    #[test]
    fn duplicate_stage_is_refused() {
        let first = record("local", vec![run("x", &[&[("gas", 1.0)]])]);
        let twice = record(
            "local",
            vec![run("x", &[&[("gas", 1.0)]]), run("x", &[&[("gas", 2.0)]])],
        );
        let err = BenchComparison::new(&first, &twice).unwrap_err();
        assert!(
            err.to_string().contains("second runs the same stage twice"),
            "{err}"
        );
    }

    #[test]
    fn no_common_stage_is_refused() {
        let first = record("local", vec![run("x", &[&[("gas", 1.0)]])]);
        let second = record("local", vec![run("y", &[&[("gas", 1.0)]])]);
        let err = BenchComparison::new(&first, &second).unwrap_err();
        assert!(err.to_string().contains("no stage in common"), "{err}");
    }

    #[test]
    fn metrics_without_an_equal_are_listed_by_side() {
        let first = record("local", vec![run("x", &[&[("gas", 1.0), ("cpu", 2.0)]])]);
        let second = record("local", vec![run("x", &[&[("gas", 1.0), ("rss", 3.0)]])]);
        let comparison = BenchComparison::new(&first, &second).unwrap();
        let one = |value: f64| MetricStatistic {
            median: value,
            min: value,
            max: value,
        };
        let expected = BTreeMap::from([
            (
                "cpu".to_string(),
                MetricComparison::OnlyInFirst {
                    statistic: one(2.0),
                },
            ),
            (
                "gas".to_string(),
                MetricComparison::Compared {
                    first: one(1.0),
                    second: one(1.0),
                },
            ),
            (
                "rss".to_string(),
                MetricComparison::OnlyInSecond {
                    statistic: one(3.0),
                },
            ),
        ]);
        let StageComparison::Compared { metrics, .. } = &comparison.stages[0] else {
            panic!("not compared: {:?}", comparison.stages[0]);
        };
        assert_eq!(metrics, &expected);
    }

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
