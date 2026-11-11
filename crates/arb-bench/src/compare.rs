// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Two bench records side by side: stages matched by their inputs, metrics by name.

use std::collections::{BTreeMap, BTreeSet};

use eyre::ensure;
use serde::Serialize;

use crate::{
    record::{BenchRecord, BenchStage, Provenance, StageRun},
    runner::bench::MetricStatistic,
};

#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct BenchComparison {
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
    /// Dropped by `aggregate` on a side whose samples still carry it.
    Partial {
        first_samples: usize,
        second_samples: usize,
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
        Ok(Self {
            first: first.provenance.clone(),
            second: second.provenance.clone(),
            stages: matched.chain(unmatched).collect(),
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
        let names: BTreeSet<&String> = first
            .result
            .samples
            .iter()
            .chain(&second.result.samples)
            .flat_map(|sample| sample.keys())
            .collect();
        let metrics = names
            .into_iter()
            .map(|name| (name.clone(), MetricComparison::new(first, second, name)))
            .collect();
        Self::Compared {
            stage: first.stage.clone(),
            first_repetitions: first.result.samples.len(),
            second_repetitions: second.result.samples.len(),
            first_command: first.command.clone(),
            second_command: second.command.clone(),
            metrics,
        }
    }
}

impl MetricComparison {
    fn new(first: &StageRun, second: &StageRun, name: &str) -> Self {
        let first_samples = samples_with(first, name);
        let second_samples = samples_with(second, name);
        match (
            first.result.metrics.get(name),
            second.result.metrics.get(name),
        ) {
            (Some(first_statistic), Some(second_statistic)) => Self::Compared {
                first: first_statistic.clone(),
                second: second_statistic.clone(),
            },
            (Some(statistic), None) if second_samples == 0 => Self::OnlyInFirst {
                statistic: statistic.clone(),
            },
            (None, Some(statistic)) if first_samples == 0 => Self::OnlyInSecond {
                statistic: statistic.clone(),
            },
            _ => Self::Partial {
                first_samples,
                second_samples,
            },
        }
    }
}

fn samples_with(run: &StageRun, name: &str) -> usize {
    run.result
        .samples
        .iter()
        .filter(|sample| sample.contains_key(name))
        .count()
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
    fn no_common_stage_lists_both_sides() {
        let first = record("local", vec![run("x", &[&[("gas", 1.0)]])]);
        let second = record("local", vec![run("y", &[&[("gas", 1.0)]])]);
        let comparison = BenchComparison::new(&first, &second).unwrap();
        assert_eq!(
            comparison.stages,
            vec![
                StageComparison::OnlyInFirst {
                    stage: stage("x", "keccak256:1")
                },
                StageComparison::OnlyInSecond {
                    stage: stage("y", "keccak256:1")
                },
            ]
        );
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
    fn metric_missing_in_some_repetitions_is_partial() {
        let first = record(
            "local",
            vec![run("x", &[&[("gas", 1.0), ("cpu", 2.0)], &[("gas", 1.0)]])],
        );
        let second = record(
            "local",
            vec![run(
                "x",
                &[&[("gas", 1.0), ("cpu", 2.0)], &[("gas", 1.0), ("cpu", 2.0)]],
            )],
        );
        let comparison = BenchComparison::new(&first, &second).unwrap();
        let StageComparison::Compared { metrics, .. } = &comparison.stages[0] else {
            panic!("not compared: {:?}", comparison.stages[0]);
        };
        assert_eq!(
            metrics["cpu"],
            MetricComparison::Partial {
                first_samples: 1,
                second_samples: 2,
            }
        );
        assert!(matches!(metrics["gas"], MetricComparison::Compared { .. }));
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
                        (
                            "flush_commit_max".to_string(),
                            MetricComparison::Partial {
                                first_samples: 1,
                                second_samples: 1,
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
                        },
                        "flush_commit_max": {
                            "result": "partial",
                            "first_samples": 1, "second_samples": 1
                        }
                    }
                },
                { "result": "only_in_second", "stage": "synthetic", "corpus": "synthetic/mega-block/short", "digest": "keccak256:2" }
            ]
        });
        assert_eq!(serde_json::to_value(&comparison).unwrap(), expected);
    }
}
