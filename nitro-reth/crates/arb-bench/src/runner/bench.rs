// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Metrics measured by the `bench` command over its repetitions.

use std::collections::{BTreeMap, BTreeSet};

use serde::{Deserialize, Serialize};

use crate::metrics::{node_reported::Series, percentile_f64};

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
            median: percentile_f64(&values, 50.0),
            min: values[0],
            max: values[values.len() - 1],
        }
    }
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
            tracing::warn!(metric = %key, "missing in some repetitions; omitted");
        }
        everywhere
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn aggregate_takes_median_min_max_and_omits_partial_keys() {
        let sample = |a: f64, b: Option<f64>| {
            let mut m = BTreeMap::from([("a".to_string(), a)]);
            if let Some(b) = b {
                m.insert("b".to_string(), b);
            }
            m
        };
        let samples = [
            sample(3.0, Some(1.0)),
            sample(1.0, None),
            sample(4.0, Some(1.0)),
            sample(2.0, Some(1.0)),
        ];
        let expected = BTreeMap::from([(
            "a".to_string(),
            MetricStatistic {
                median: 3.0,
                min: 1.0,
                max: 4.0,
            },
        )]);
        assert_eq!(aggregate(&samples), expected);
    }
}
