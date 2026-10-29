// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! One benchmark run: one commit, one machine setup, every stage that ran.

use chrono::{SecondsFormat, Utc};
use serde::{Deserialize, Serialize};

use crate::runner::bench::BenchResult;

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
    Synthetic { corpus: String, digest: String },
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
}

#[cfg(test)]
mod tests {
    use super::*;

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
            }]
        });
        let record: BenchRecord = serde_json::from_value(json.clone()).unwrap();
        assert_eq!(serde_json::to_value(&record).unwrap(), json);
    }
}
