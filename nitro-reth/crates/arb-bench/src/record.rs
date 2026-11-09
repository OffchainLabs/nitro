// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! One benchmark run: one commit, one machine setup, every stage that ran.

use std::path::Path;

use chrono::{SecondsFormat, Utc};
use eyre::ensure;
use serde::{Deserialize, Serialize};

use crate::{
    metrics::definitions::MetricDefinitions, report::json::read_json, runner::bench::BenchResult,
};

pub const RECORD_VERSION: u32 = 1;

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct Provenance {
    pub commit: String,
    pub setup: String,
    pub date: String,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct BenchRecord {
    pub version: u32,
    #[serde(flatten)]
    pub provenance: Provenance,
    pub runs: Vec<StageRun>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct StageRun {
    #[serde(flatten)]
    pub stage: BenchStage,
    pub command: String,
    pub result: BenchResult,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "stage", rename_all = "snake_case")]
pub enum BenchStage {
    Synthetic {
        corpus: String,
        digest: String,
    },
    HistoricalReplay {
        chain: String,
        from: u64,
        count: u64,
    },
}

impl BenchStage {
    pub fn metric_definitions(&self) -> eyre::Result<MetricDefinitions> {
        let json = match self {
            Self::Synthetic { .. } => include_str!("../../../bench/metrics/synthetic.json"),
            Self::HistoricalReplay { .. } => {
                include_str!("../../../bench/metrics/historical_replay.json")
            }
        };
        Ok(serde_json::from_str(json)?)
    }

    pub fn name(&self) -> String {
        match self {
            Self::Synthetic { corpus, .. } => corpus.clone(),
            Self::HistoricalReplay { chain, from, count } => {
                format!("{chain} {}..{}", from + 1, from + count)
            }
        }
    }
}

#[derive(Deserialize)]
struct RecordVersion {
    version: u32,
}

impl BenchRecord {
    pub fn new(commit: String, setup: String, runs: Vec<StageRun>) -> Self {
        Self {
            version: RECORD_VERSION,
            provenance: Provenance {
                commit,
                setup,
                date: Utc::now().to_rfc3339_opts(SecondsFormat::Secs, true),
            },
            runs,
        }
    }

    pub fn read(path: &Path) -> eyre::Result<Self> {
        let RecordVersion { version } = read_json(path)?;
        ensure!(
            version == RECORD_VERSION,
            "unsupported record version {version} in {}",
            path.display()
        );
        read_json(path)
    }
}

#[cfg(test)]
mod tests {
    use std::fs;

    use super::*;
    use crate::report::json::write_json;

    #[test]
    fn record_round_trips_through_json() {
        let json = serde_json::json!({
            "version": 1,
            "commit": "32c2a898",
            "setup": "i7ie-3xlarge",
            "date": "2026-10-23T14:02:11Z",
            "runs": [{
                "stage": "synthetic",
                "corpus": "synthetic/mega-block/short",
                "digest": "keccak256:9f1c",
                "command": "arb-reth node --chain <datadir>/genesis.json --datadir <datadir>",
                "result": {
                    "samples": [{ "gas_per_second": 1.0 }, { "gas_per_second": 3.0 }],
                    "metrics": { "gas_per_second": { "median": 2.0, "min": 1.0, "max": 3.0 } }
                }
            }, {
                "stage": "historical_replay",
                "chain": "robinhood-mainnet",
                "from": 8000000,
                "count": 100000,
                "command": "arb-reth node --chain genesis/robinhood-mainnet.json --datadir <datadir>",
                "result": { "samples": [{ "gas_per_second": 1.0 }], "metrics": { "gas_per_second": { "median": 1.0, "min": 1.0, "max": 1.0 } } }
            }]
        });
        let record: BenchRecord = serde_json::from_value(json.clone()).unwrap();
        assert_eq!(serde_json::to_value(&record).unwrap(), json);
        assert_eq!(
            record.runs[1].stage.name(),
            "robinhood-mainnet 8000001..8100000"
        );
    }

    #[test]
    fn every_stage_has_metric_definitions() {
        let stages = [
            BenchStage::Synthetic {
                corpus: String::new(),
                digest: String::new(),
            },
            BenchStage::HistoricalReplay {
                chain: String::new(),
                from: 0,
                count: 0,
            },
        ];
        for stage in stages {
            assert!(!stage.metric_definitions().unwrap().metrics.is_empty());
        }
    }

    #[test]
    fn read_rejects_other_versions() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("record.json");
        let record = BenchRecord::new("abc".into(), "local".into(), vec![]);
        write_json(&record, &path).unwrap();
        assert_eq!(BenchRecord::read(&path).unwrap(), record);

        fs::write(&path, r#"{ "version": 2 }"#).unwrap();
        let err = BenchRecord::read(&path).unwrap_err();
        assert!(
            err.to_string().contains("unsupported record version 2"),
            "{err}"
        );
    }
}
