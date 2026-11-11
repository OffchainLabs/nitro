// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Historical replay: a snapshot datadir fed by a consensus node that is already running.

use std::{
    fs,
    path::PathBuf,
    process::Command,
    sync::atomic::Ordering,
    thread,
    time::{Duration, Instant},
};

use alloy_primitives::{B256, U64};
use arb_node::chainspec::BuiltinChain;
use eyre::{WrapErr, bail, ensure};
use libc::{SIGTERM, kill, pid_t};
use serde::de::DeserializeOwned;
use serde_json::{Value, from_value, json};
use tracing::info;

use crate::{
    metrics::node_reported::{self, Series},
    record::{BenchStage, StageRun},
    runner::{
        bench::{BenchConfig, Repetition, run_bench},
        subprocess::{
            INTERRUPTED, METRICS_PORT, NodeProcess, SubprocessConfig, wait_for_ready,
            write_jwt_secret,
        },
    },
};

const POLL_INTERVAL: Duration = Duration::from_millis(500);
const STALL_TIMEOUT: Duration = Duration::from_mins(5);
const STARTUP_TIMEOUT: Duration = Duration::from_mins(10);
const SHUTDOWN_GRACE: Duration = Duration::from_mins(10);

pub struct HistoricalReplayStage {
    pub chain: BuiltinChain,
    pub from: u64,
    pub count: u64,
    pub end_hash: B256,
    pub datadir: PathBuf,
}

impl HistoricalReplayStage {
    pub fn run(&self, config: &BenchConfig) -> eyre::Result<StageRun> {
        let target = self.from + self.count;
        let chain: &'static str = self.chain.into();
        let stage = BenchStage::HistoricalReplay {
            chain: chain.to_string(),
            from: self.from,
            count: self.count,
        };
        let definitions = stage.metric_definitions()?;
        let mut subprocess = SubprocessConfig::new(
            config.arbreth_binary.clone(),
            PathBuf::from(chain),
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
            let outcome = wait_for_ready(&client, &url, subprocess.startup_timeout, &mut node)
                .and_then(|()| self.feed_until(&client, &url, &mut node, target));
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
                    ensure!(
                        current >= self.from,
                        "datadir at block {current}, below {}",
                        self.from
                    );
                    if current > head {
                        head = current;
                        last_progress = Instant::now();
                    }
                    if head == self.from {
                        start = Instant::now();
                    }
                    ensure!(
                        head <= target,
                        "fed to block {head}, past {target}; sync-till-block must be from + count"
                    );
                    if head == target {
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
            hash == self.end_hash,
            "block {target} hash {hash}, expected {}",
            self.end_hash
        );
        let node_metrics =
            node_reported::scrape(client, &format!("http://127.0.0.1:{METRICS_PORT}/metrics"))?;
        Ok((node_metrics, seconds))
    }

    fn unwind(&self, subprocess: &SubprocessConfig) -> eyre::Result<()> {
        info!(to_block = self.from, "unwind");
        let mut unwind = Command::new(&subprocess.binary)
            .args(["stage", "unwind", "--chain"])
            .arg(&subprocess.genesis)
            .arg("--datadir")
            .arg(&self.datadir)
            .args(["to-block", &self.from.to_string()])
            .spawn()
            .wrap_err_with(|| format!("run {}", subprocess.binary.display()))?;
        let mut signalled = false;
        let status = loop {
            if let Some(status) = unwind.try_wait()? {
                break status;
            }
            if INTERRUPTED.load(Ordering::Relaxed) && !signalled {
                // SAFETY: `kill` with a pid this process spawned and a valid signal number.
                unsafe { kill(unwind.id() as pid_t, SIGTERM) };
                signalled = true;
            }
            thread::sleep(POLL_INTERVAL);
        };
        ensure!(!signalled, "interrupted during unwind");
        ensure!(status.success(), "arb-reth stage unwind: {status}");
        Ok(())
    }
}

fn block_number(client: &reqwest::blocking::Client, url: &str) -> eyre::Result<u64> {
    let number: U64 = rpc(client, url, "eth_blockNumber", json!([]))?;
    Ok(number.to())
}

fn block_hash(client: &reqwest::blocking::Client, url: &str, number: u64) -> eyre::Result<B256> {
    let params = json!([format!("{number:#x}"), false]);
    let mut block: Value = rpc(client, url, "eth_getBlockByNumber", params)?;
    from_value(block["hash"].take()).wrap_err_with(|| format!("block {number}"))
}

fn rpc<T: DeserializeOwned>(
    client: &reqwest::blocking::Client,
    url: &str,
    method: &str,
    params: Value,
) -> eyre::Result<T> {
    let body = json!({ "jsonrpc": "2.0", "id": 1, "method": method, "params": params });
    let mut response: Value = client
        .post(url)
        .json(&body)
        .send()?
        .error_for_status()?
        .json()?;
    if let Some(error) = response.get("error") {
        bail!("{method}: {error}");
    }
    Ok(from_value(response["result"].take())?)
}
