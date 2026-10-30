// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::path::Path;

pub fn write_json<T: serde::Serialize>(value: &T, path: &Path) -> eyre::Result<()> {
    if let Some(parent) = path.parent() {
        std::fs::create_dir_all(parent)?;
    }
    let mut bytes = serde_json::to_vec_pretty(value)?;
    bytes.push(b'\n');
    std::fs::write(path, bytes)?;
    Ok(())
}

pub fn read_json<T: serde::de::DeserializeOwned>(path: &Path) -> eyre::Result<T> {
    let bytes = std::fs::read(path)?;
    Ok(serde_json::from_slice(&bytes)?)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::metrics::{BlockMetric, HostInfo, RunResult, SummaryMetrics};

    #[test]
    fn round_trip_run_result() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("r.json");
        let r = RunResult {
            manifest_name: "t".into(),
            blocks: vec![BlockMetric {
                block_number: 1,
                wall_clock_ns: 100,
                cpu_ns: 80,
                gas_used: 21000,
                tx_count: 1,
                success_count: 1,
                rss_bytes: 1_000_000,
            }],
            windows: vec![],
            summary: SummaryMetrics::default(),
            host: HostInfo::default(),
            node_metrics: Default::default(),
        };
        write_json(&r, &path).unwrap();
        let r2: RunResult = read_json(&path).unwrap();
        assert_eq!(r2.blocks.len(), 1);
        assert_eq!(r2.manifest_name, "t");
    }
}
