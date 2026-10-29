// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::path::Path;

use eyre::ensure;

use crate::{
    compare::BenchComparison,
    metrics::RunResult,
    record::{BenchRecord, RECORD_VERSION},
    report::compare::ComparisonReport,
    runner::abba::AbbaResult,
};

pub fn write_run_result(result: &RunResult, path: &Path) -> eyre::Result<()> {
    write_json(result, path)
}

pub fn write_abba_result(result: &AbbaResult, path: &Path) -> eyre::Result<()> {
    write_json(result, path)
}

pub fn write_comparison(report: &ComparisonReport, path: &Path) -> eyre::Result<()> {
    write_json(report, path)
}

pub fn write_bench_record(record: &BenchRecord, path: &Path) -> eyre::Result<()> {
    write_json(record, path)
}

pub fn write_bench_comparison(comparison: &BenchComparison, path: &Path) -> eyre::Result<()> {
    write_json(comparison, path)
}

pub fn read_run_result(path: &Path) -> eyre::Result<RunResult> {
    let bytes = std::fs::read(path)?;
    Ok(serde_json::from_slice(&bytes)?)
}

pub fn read_abba_result(path: &Path) -> eyre::Result<AbbaResult> {
    let bytes = std::fs::read(path)?;
    Ok(serde_json::from_slice(&bytes)?)
}

pub fn read_bench_record(path: &Path) -> eyre::Result<BenchRecord> {
    let bytes = std::fs::read(path)?;
    let record: BenchRecord = serde_json::from_slice(&bytes)?;
    ensure!(
        record.version == RECORD_VERSION,
        "unsupported record version {} in {}",
        record.version,
        path.display()
    );
    Ok(record)
}

fn write_json<T: serde::Serialize>(value: &T, path: &Path) -> eyre::Result<()> {
    if let Some(parent) = path.parent() {
        std::fs::create_dir_all(parent)?;
    }
    let mut bytes = serde_json::to_vec_pretty(value)?;
    bytes.push(b'\n');
    std::fs::write(path, bytes)?;
    Ok(())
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
        write_run_result(&r, &path).unwrap();
        let r2 = read_run_result(&path).unwrap();
        assert_eq!(r2.blocks.len(), 1);
        assert_eq!(r2.manifest_name, "t");
    }

    #[test]
    fn bench_record_round_trips_and_rejects_other_versions() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("record.json");
        let record = BenchRecord::new("abc".into(), "local".into(), vec![]);
        write_bench_record(&record, &path).unwrap();
        assert_eq!(read_bench_record(&path).unwrap(), record);

        let mut other = record.clone();
        other.version += 1;
        write_bench_record(&other, &path).unwrap();
        let err = read_bench_record(&path).unwrap_err();
        assert!(
            err.to_string().contains("unsupported record version"),
            "{err}"
        );
    }
}
