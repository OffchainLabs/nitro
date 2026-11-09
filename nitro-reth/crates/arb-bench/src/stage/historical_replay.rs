// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Historical replay: a snapshot datadir fed by a consensus node that is already running.

use std::{
    fs,
    path::{Path, PathBuf},
    process::Command,
    sync::atomic::Ordering,
    thread,
    time::{Duration, Instant},
};

use eyre::{WrapErr, bail, ensure, eyre};
use tracing::info;

use crate::{
    metrics::{
        definitions::MetricDefinitions,
        node_reported::{self, Series},
    },
    record::{BenchStage, StageRun},
    runner::{
        bench::{BenchConfig, Repetition, run_bench},
        subprocess::{
            INTERRUPTED, METRICS_PORT, NodeProcess, SubprocessConfig, wait_for_ready,
            write_jwt_secret,
        },
    },
};

pub const METRIC_DEFINITIONS: &str = "nitro-reth/bench/metrics/historical_replay.json";

const POLL_INTERVAL: Duration = Duration::from_millis(500);
const STALL_TIMEOUT: Duration = Duration::from_secs(5 * 60);
const STARTUP_TIMEOUT: Duration = Duration::from_secs(10 * 60);
const SHUTDOWN_GRACE: Duration = Duration::from_secs(10 * 60);

pub struct HistoricalReplayStage {
    pub chain: String,
    pub from: u64,
    pub count: u64,
    pub end_hash: String,
    pub datadir: PathBuf,
}

impl HistoricalReplayStage {
    pub fn run(&self, config: &BenchConfig) -> eyre::Result<StageRun> {
        let definitions = MetricDefinitions::from_path(Path::new(METRIC_DEFINITIONS))?;
        let target = self.from + self.count;
        let stage = BenchStage::HistoricalReplay {
            chain: self.chain.clone(),
            from: self.from,
            count: self.count,
        };
        let mut subprocess = SubprocessConfig::new(
            config.arbreth_binary.clone(),
            PathBuf::from(format!("nitro-reth/genesis/{}.json", self.chain)),
            self.datadir.clone(),
        );
        subprocess.metrics_port = Some(METRICS_PORT);
        subprocess.arbos_version = None;
        subprocess.startup_timeout = STARTUP_TIMEOUT;
        let command = subprocess.command_line();
        let url = format!("http://127.0.0.1:{}", subprocess.http_port);
        let client = reqwest::blocking::Client::builder()
            .timeout(subprocess.request_timeout)
            .tls_certs_only([])
            .build()?;
        let result = run_bench(config, &definitions, |scratch| {
            ensure!(!INTERRUPTED.load(Ordering::Relaxed), "interrupted");
            fs::create_dir_all(scratch)?;
            write_jwt_secret(&subprocess.jwt_secret_path)?;
            self.unwind(&subprocess)?;
            let mut node = NodeProcess::spawn(&subprocess)?;
            wait_for_ready(&client, &url, subprocess.startup_timeout, &mut node)?;
            let outcome = self.feed_until(&client, &url, &mut node, target);
            let stopped = node.terminate(SHUTDOWN_GRACE);
            let (node_metrics, seconds) = outcome?;
            stopped?;
            Ok(Repetition {
                node_metrics,
                seconds,
            })
        })?;
        Ok(StageRun {
            stage,
            command,
            result,
        })
    }

    fn feed_until(
        &self,
        client: &reqwest::blocking::Client,
        url: &str,
        node: &mut NodeProcess,
        target: u64,
    ) -> eyre::Result<(Series, f64)> {
        let mut start = Instant::now();
        let mut last_progress = Instant::now();
        let mut head = self.from;
        loop {
            ensure!(
                !INTERRUPTED.load(Ordering::Relaxed),
                "interrupted at block {head}"
            );
            if let Some(status) = node.try_wait()? {
                bail!("arb-reth exited at block {head}: {status}");
            }
            let last_error = match block_number(client, url) {
                Ok(current) => {
                    if current > head {
                        head = current;
                        last_progress = Instant::now();
                    }
                    if head == self.from {
                        start = Instant::now();
                    }
                    if head >= target {
                        break;
                    }
                    None
                }
                Err(err) => Some(err),
            };
            if last_progress.elapsed() >= STALL_TIMEOUT {
                let cause = match &last_error {
                    Some(err) => format!("last error: {err}"),
                    None => "is the consensus node feeding?".into(),
                };
                bail!("no new block for {STALL_TIMEOUT:?} at block {head}; {cause}");
            }
            thread::sleep(POLL_INTERVAL);
        }
        let seconds = start.elapsed().as_secs_f64();
        let hash = block_hash(client, url, target)?;
        ensure!(
            same_hash(&hash, &self.end_hash),
            "block {target} hash {hash}, expected {}",
            self.end_hash
        );
        let node_metrics =
            node_reported::scrape(client, &format!("http://127.0.0.1:{METRICS_PORT}/metrics"))?;
        Ok((node_metrics, seconds))
    }

    fn unwind(&self, subprocess: &SubprocessConfig) -> eyre::Result<()> {
        info!(to_block = self.from, "unwind");
        let status = Command::new(&subprocess.binary)
            .args(["stage", "unwind", "--chain"])
            .arg(&subprocess.genesis)
            .arg("--datadir")
            .arg(&self.datadir)
            .args(["to-block", &self.from.to_string()])
            .status()
            .wrap_err_with(|| format!("run {}", subprocess.binary.display()))?;
        ensure!(status.success(), "arb-reth stage unwind: {status}");
        Ok(())
    }
}

fn same_hash(first: &str, second: &str) -> bool {
    let strip = |hash: &str| hash.trim_start_matches("0x").to_ascii_lowercase();
    strip(first) == strip(second)
}

fn block_number(client: &reqwest::blocking::Client, url: &str) -> eyre::Result<u64> {
    let result = rpc(client, url, "eth_blockNumber", serde_json::json!([]))?;
    let hex = result
        .as_str()
        .ok_or_else(|| eyre!("eth_blockNumber: {result}"))?;
    Ok(u64::from_str_radix(hex.trim_start_matches("0x"), 16)?)
}

fn block_hash(client: &reqwest::blocking::Client, url: &str, number: u64) -> eyre::Result<String> {
    let params = serde_json::json!([format!("{number:#x}"), false]);
    let result = rpc(client, url, "eth_getBlockByNumber", params)?;
    result["hash"]
        .as_str()
        .map(str::to_owned)
        .ok_or_else(|| eyre!("block {number}: {result}"))
}

fn rpc(
    client: &reqwest::blocking::Client,
    url: &str,
    method: &str,
    params: serde_json::Value,
) -> eyre::Result<serde_json::Value> {
    let body = serde_json::json!({ "jsonrpc": "2.0", "id": 1, "method": method, "params": params });
    let mut response: serde_json::Value = client
        .post(url)
        .json(&body)
        .send()?
        .error_for_status()?
        .json()?;
    if let Some(error) = response.get("error") {
        bail!("{method}: {error}");
    }
    Ok(response["result"].take())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn hashes_compare_without_prefix_or_case() {
        assert!(same_hash("0xABcd", "abCD"));
        assert!(!same_hash("0xabcd", "0xabce"));
    }
}
