// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Metrics measured by the `bench` command over its repetitions.

use std::{
    collections::{BTreeMap, BTreeSet},
    num::NonZeroUsize,
    path::PathBuf,
};

use eyre::{ensure, eyre};
use serde::{Deserialize, Serialize};
use tracing::{info, warn};

use super::{
    RunnerConfig, Workload,
    subprocess::{METRICS_PORT, SubprocessConfig, SubprocessRunner},
};
use crate::metrics::{
    definitions::{MetricDefinition, MetricDefinitions},
    median_f64,
    node_reported::Series,
};

#[derive(Debug, Clone)]
pub struct BenchConfig {
    pub repetitions: NonZeroUsize,
    pub arbreth_binary: PathBuf,
    pub genesis: PathBuf,
    pub work_dir: PathBuf,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct BenchResult {
    pub samples: Vec<Series>,
    pub metrics: BTreeMap<String, MetricStatistic>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MetricStatistic {
    pub median: f64,
    pub min: f64,
    pub max: f64,
}

impl BenchResult {
    pub fn new(samples: Vec<Series>) -> Self {
        let metrics = aggregate(&samples);
        Self { samples, metrics }
    }
}

impl MetricStatistic {
    fn from_values(mut values: Vec<f64>) -> Self {
        values.sort_by(f64::total_cmp);
        Self {
            median: median_f64(&values),
            min: values[0],
            max: values[values.len() - 1],
        }
    }
}

pub fn run_bench(
    config: &BenchConfig,
    definitions: &MetricDefinitions,
    workload: &Workload,
) -> eyre::Result<BenchResult> {
    let mut samples = Vec::with_capacity(config.repetitions.get());
    for repetition in 0..config.repetitions.get() {
        info!(repetition, "bench");
        // Fresh node per repetition: empty data dir, new process.
        let data_dir = config.work_dir.join(format!("repetition-{repetition}"));
        let mut subprocess = SubprocessConfig::new(
            config.arbreth_binary.clone(),
            config.genesis.clone(),
            data_dir.clone(),
        );
        subprocess.metrics_port = Some(METRICS_PORT);
        let result =
            SubprocessRunner::new(RunnerConfig::default(), subprocess).run(workload.clone())?;
        // Clear data dir after each repetition.
        std::fs::remove_dir_all(&data_dir)?;
        let seconds = result.summary.total_wall_clock_ns as f64 / 1e9;
        samples.push(sample(definitions, &result.node_metrics, seconds)?);
    }
    Ok(BenchResult::new(samples))
}

fn sample(
    definitions: &MetricDefinitions,
    reported: &Series,
    seconds: f64,
) -> eyre::Result<Series> {
    ensure!(seconds > 0.0, "run measured no wall time");
    let mut sample = Series::new();
    for definition in &definitions.metrics {
        match definition {
            MetricDefinition::Series { name } => {
                sample.insert(name.clone(), reported_value(reported, name)?);
            }
            MetricDefinition::Histogram { name } => {
                let count = reported_value(reported, &format!("{name}_count"))?;
                if count == 0.0 {
                    warn!(metric = name, "no observations; omitted");
                    continue;
                }
                let sum = reported_value(reported, &format!("{name}_sum"))?;
                let max = reported_value(reported, &format!("{name}{{quantile=\"1\"}}"))?;
                sample.insert(format!("{name}_mean"), sum / count);
                sample.insert(format!("{name}_max"), max);
            }
            MetricDefinition::Rate { name, counter } => {
                sample.insert(name.clone(), reported_value(reported, counter)? / seconds);
            }
        }
    }
    Ok(sample)
}

fn reported_value(reported: &Series, key: &str) -> eyre::Result<f64> {
    let value = reported
        .get(key)
        .copied()
        .ok_or_else(|| eyre!("node did not report {key}"))?;
    ensure!(value.is_finite(), "node reported {key} = {value}");
    Ok(value)
}

fn aggregate(samples: &[Series]) -> BTreeMap<String, MetricStatistic> {
    keys_present_in_every_sample(samples)
        .map(|key| {
            let values = samples.iter().map(|sample| sample[key]).collect();
            (key.clone(), MetricStatistic::from_values(values))
        })
        .collect()
}

fn keys_present_in_every_sample(samples: &[Series]) -> impl Iterator<Item = &String> {
    let all_keys: BTreeSet<&String> = samples.iter().flat_map(|sample| sample.keys()).collect();
    all_keys.into_iter().filter(move |key| {
        let everywhere = samples.iter().all(|sample| sample.contains_key(*key));
        if !everywhere {
            warn!(metric = %key, "missing in some repetitions; omitted");
        }
        everywhere
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn definitions() -> MetricDefinitions {
        serde_json::from_str(
            r#"{"metrics":[{"kind":"series","name":"cpu"},{"kind":"histogram","name":"exec"},
            {"kind":"histogram","name":"flush"},{"kind":"rate","name":"gas_per_second","counter":"gas"}]}"#,
        )
        .unwrap()
    }

    fn series(pairs: &[(&str, f64)]) -> Series {
        pairs.iter().map(|(k, v)| (k.to_string(), *v)).collect()
    }

    #[test]
    fn sample_takes_series_histogram_mean_max_and_rates() {
        let reported = series(&[
            ("cpu", 1.0),
            ("gas", 8.0),
            ("exec_count", 2.0),
            ("exec_sum", 3.0),
            (r#"exec{quantile="1"}"#, 2.5),
            ("flush_count", 0.0),
        ]);
        let expected = series(&[
            ("cpu", 1.0),
            ("exec_mean", 1.5),
            ("exec_max", 2.5),
            ("gas_per_second", 4.0),
        ]);
        assert_eq!(sample(&definitions(), &reported, 2.0).unwrap(), expected);
    }

    #[test]
    fn sample_fails_on_missing_series() {
        let err = sample(&definitions(), &series(&[]), 1.0).unwrap_err();
        assert!(err.to_string().contains("cpu"), "{err}");
    }

    #[test]
    fn sample_fails_on_non_finite_value() {
        let reported = series(&[("cpu", f64::NAN)]);
        let err = sample(&definitions(), &reported, 1.0).unwrap_err();
        assert!(err.to_string().contains("cpu"), "{err}");
    }

    #[test]
    fn aggregate_takes_median_min_max_and_omits_partial_keys() {
        let samples = [
            series(&[("a", 3.0), ("b", 1.0)]),
            series(&[("a", 1.0)]),
            series(&[("a", 4.0), ("b", 1.0)]),
            series(&[("a", 2.0), ("b", 1.0)]),
        ];
        let statistic = MetricStatistic {
            median: 2.5,
            min: 1.0,
            max: 4.0,
        };
        let expected = BTreeMap::from([("a".to_string(), statistic)]);
        assert_eq!(aggregate(&samples), expected);
    }
}
