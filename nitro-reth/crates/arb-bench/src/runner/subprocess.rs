// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Drives a real `arb-reth` subprocess via the `nitroexecution_digestMessage` RPC.

use std::{
    fs,
    io::{BufRead, BufReader},
    path::{Path, PathBuf},
    process::{Child, Command, ExitStatus, Stdio},
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    thread,
    time::{Duration, Instant},
};

use alloy_eips::eip2718::Encodable2718;
use alloy_primitives::Address;
use arb_chainspec::arbos_version::MAX_ARBOS_VERSION_SUPPORTED;
use base64::{Engine as _, engine::general_purpose::STANDARD as B64};
use eyre::{bail, ensure, eyre};
use libc::{SIG_DFL, SIGINT, SIGTERM, c_int, kill, pid_t, sighandler_t, signal};
use rand::{Rng, SeedableRng, rngs::ChaCha20Rng};
use serde::{Deserialize, Serialize};
use tracing::{info, warn};

use super::{BlockInput, RunnerConfig, Workload};
use crate::metrics::{
    BlockMetric, HostInfo, RunResult, SummaryMetrics,
    clock::{CpuClock, Stopwatch},
    memory::RssMonitor,
    node_reported,
    rolling::build_windows,
};

const L1_KIND_L2_MESSAGE: u8 = 3;
const L1_KIND_INIT_MSG: u8 = 11;
const L2_KIND_BATCH: u8 = 3;
const L2_KIND_SIGNED_TX: u8 = 4;
const SEQUENCER_SENDER: Address =
    alloy_primitives::address!("a4b000000000000000000073657175656e636572");
const METRICS_SUMMARY_WINDOW_SECS: u64 = 86_400;

const HTTP_PORT: u16 = 38545;
const AUTHRPC_PORT: u16 = 38551;
pub const METRICS_PORT: u16 = 38552;

const DROP_GRACE: Duration = Duration::from_secs(30);

pub static INTERRUPTED: AtomicBool = AtomicBool::new(false);

#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct SubprocessConfig {
    pub binary: PathBuf,
    pub genesis: PathBuf,
    pub data_dir: PathBuf,
    pub http_port: u16,
    pub authrpc_port: u16,
    /// Wait this long for the node's HTTP RPC to come up before failing.
    pub startup_timeout: Duration,
    /// Per-request timeout for digestMessage.
    pub request_timeout: Duration,
    /// Persist a JWT secret and emit its path; arb-reth requires authrpc auth.
    pub jwt_secret_path: PathBuf,
    /// Block-buffer flush interval passed to arb-reth.
    pub flush_interval: u64,
    /// Stream the node's stderr to our stderr.
    pub stream_node_logs: bool,
    pub metrics_port: Option<u16>,
    pub arbos_version: Option<u64>,
}

impl SubprocessConfig {
    /// Build a config rooted at `data_dir`. Caller is responsible for picking
    /// non-conflicting ports.
    pub fn new(binary: PathBuf, genesis: PathBuf, data_dir: PathBuf) -> Self {
        let jwt_secret_path = data_dir.join("jwt.hex");
        let stream = std::env::var("ARBRETH_BENCH_STREAM_LOGS").is_ok();
        Self {
            binary,
            genesis,
            data_dir,
            http_port: HTTP_PORT,
            authrpc_port: AUTHRPC_PORT,
            startup_timeout: Duration::from_secs(60),
            request_timeout: Duration::from_secs(30),
            jwt_secret_path,
            flush_interval: 128,
            stream_node_logs: stream,
            metrics_port: None,
            arbos_version: Some(MAX_ARBOS_VERSION_SUPPORTED),
        }
    }

    /// Paths replaced by placeholders so records from different machines compare equal.
    pub fn command_line(&self) -> String {
        let data_dir = self.data_dir.to_str().expect("datadir utf8");
        self.env()
            .into_iter()
            .map(|(key, value)| format!("{key}={value}"))
            .chain(std::iter::once("arb-reth".to_string()))
            .chain(
                self.args()
                    .into_iter()
                    .map(|arg| arg.replace(data_dir, "<datadir>")),
            )
            .collect::<Vec<_>>()
            .join(" ")
    }

    fn args(&self) -> Vec<String> {
        let mut args: Vec<String> = [
            "node",
            "--chain",
            self.genesis.to_str().expect("genesis path utf8"),
            "--datadir",
            self.data_dir.to_str().expect("datadir utf8"),
            "--http",
            "--http.addr",
            "127.0.0.1",
            "--http.port",
            &self.http_port.to_string(),
            "--http.api",
            "eth,web3,net",
            "--authrpc.addr",
            "127.0.0.1",
            "--authrpc.port",
            &self.authrpc_port.to_string(),
            "--authrpc.jwtsecret",
            self.jwt_secret_path.to_str().expect("jwt path utf8"),
            "--disable-discovery",
            "--db.exclusive=true",
            "--db.sync-mode=safe-no-sync",
        ]
        .into_iter()
        .map(String::from)
        .collect();
        if let Some(port) = self.metrics_port {
            args.push(format!("--metrics=127.0.0.1:{port}"));
            args.push(format!(
                "--metrics-summary-window={METRICS_SUMMARY_WINDOW_SECS}"
            ));
        }
        let log_filter = std::env::var("ARBRETH_BENCH_NODE_LOG").unwrap_or_else(|_| "warn".into());
        args.push(format!("--log.stdout.filter={log_filter}"));
        args
    }

    fn env(&self) -> Vec<(&'static str, String)> {
        let mut env = vec![("ARB_FLUSH_INTERVAL", self.flush_interval.to_string())];
        if let Some(version) = self.arbos_version {
            env.push(("ARB_INITIAL_ARBOS_VERSION", version.to_string()));
        }
        env
    }
}

pub struct SubprocessRunner {
    config: RunnerConfig,
    sub: SubprocessConfig,
}

/// Per-block CPU and RSS samplers bound to the node's pid.
struct NodeProbes {
    cpu: CpuClock,
    rss: RssMonitor,
}

impl NodeProbes {
    fn for_pid(pid: u32) -> Self {
        let cpu = CpuClock::for_pid(pid).unwrap_or_else(|| {
            warn!(
                node_pid = pid,
                "node CPU clock unavailable; cpu_ns will be reported as 0"
            );
            CpuClock::unavailable()
        });
        let mut rss = RssMonitor::for_pid(pid);
        if rss.current_rss() == 0 {
            warn!(
                node_pid = pid,
                "node RSS unreadable; rss_bytes will be reported as 0"
            );
        }
        Self { cpu, rss }
    }
}

impl SubprocessRunner {
    pub fn new(config: RunnerConfig, sub: SubprocessConfig) -> Self {
        Self { config, sub }
    }

    pub fn run(&mut self, workload: Workload) -> eyre::Result<RunResult> {
        std::fs::create_dir_all(&self.sub.data_dir)?;
        write_jwt_secret(&self.sub.jwt_secret_path)?;

        // Inject the workload's funded accounts and deployed contracts into
        // a copy of the genesis file in data_dir; point arb-reth at that copy.
        let custom_genesis = self.sub.data_dir.join("genesis.json");
        build_custom_genesis(&self.sub.genesis, &custom_genesis, &workload)?;
        let mut sub = self.sub.clone();
        sub.genesis = custom_genesis;
        sub.arbos_version = Some(workload.arbos_version);

        info!(
            data_dir = %sub.data_dir.display(),
            http_port = sub.http_port,
            "spawning arb-reth subprocess"
        );
        let mut node = NodeProcess::spawn(&sub)?;
        let mut probes = NodeProbes::for_pid(node.pid());
        let url = format!("http://127.0.0.1:{}", self.sub.http_port);
        // The node is reached over plain HTTP, and the bench container has no system CA
        // certificates for the default TLS setup to load.
        let client = reqwest::blocking::Client::builder()
            .timeout(self.sub.request_timeout)
            .tls_certs_only([])
            .build()?;
        wait_for_ready(&client, &url, self.sub.startup_timeout, &mut node)?;

        let mut msg_idx: u64 = 0;
        send_init_message(&client, &url, workload.chain_id, &mut msg_idx)?;

        let mut blocks = Vec::with_capacity(workload.blocks.len());
        for block in &workload.blocks {
            let metric = self.execute_one_block(&client, &url, &mut msg_idx, block, &mut probes)?;
            blocks.push(metric);
        }

        let node_metrics = match self.sub.metrics_port {
            Some(port) => {
                node_reported::scrape(&client, &format!("http://127.0.0.1:{port}/metrics"))?
            }
            None => Default::default(),
        };
        node.shutdown();

        let windows = build_windows(&blocks, self.config.rolling_window_blocks);
        let summary = SummaryMetrics::from_blocks(&blocks, &windows);
        Ok(RunResult {
            manifest_name: workload.manifest_name,
            blocks,
            windows,
            summary,
            host: HostInfo::collect(),
            node_metrics,
        })
    }

    fn execute_one_block(
        &self,
        client: &reqwest::blocking::Client,
        url: &str,
        msg_idx: &mut u64,
        block: &BlockInput,
        probes: &mut NodeProbes,
    ) -> eyre::Result<BlockMetric> {
        let l2_msg = encode_l2_batch(&block.txs);
        let body = serde_json::json!({
            "jsonrpc": "2.0",
            "id": *msg_idx,
            "method": "nitroexecution_digestMessage",
            "params": [
                *msg_idx,
                {
                    "message": {
                        "header": {
                            "kind": L1_KIND_L2_MESSAGE,
                            "sender": format!("{SEQUENCER_SENDER:#x}"),
                            "blockNumber": block.block_number,
                            "timestamp": block.timestamp,
                            "requestId": null,
                            "baseFeeL1": format!("{}", block.base_fee),
                        },
                        "l2Msg": B64.encode(&l2_msg),
                    },
                    "delayedMessagesRead": 1u64,
                },
                serde_json::Value::Null,
            ],
        });

        let sw = Stopwatch::start_with(probes.cpu);
        let resp = client.post(url).json(&body).send()?.error_for_status()?;
        let json: serde_json::Value = resp.json()?;
        let (wall, cpu) = sw.elapsed_ns();

        if let Some(err) = json.get("error") {
            return Err(eyre!("digestMessage error: {err}"));
        }
        let rss = probes.rss.current_rss();
        *msg_idx += 1;

        // Pull the actual gas + tx count from the produced block.
        let (gas_used, tx_count, success_count) = fetch_block_stats(client, url)?;

        Ok(BlockMetric {
            block_number: block.block_number,
            wall_clock_ns: wall,
            cpu_ns: cpu,
            gas_used,
            tx_count,
            success_count,
            rss_bytes: rss,
        })
    }
}

fn fetch_block_stats(
    client: &reqwest::blocking::Client,
    url: &str,
) -> eyre::Result<(u64, usize, usize)> {
    let body = serde_json::json!({
        "jsonrpc": "2.0",
        "id": 1,
        "method": "eth_getBlockByNumber",
        "params": ["latest", false],
    });
    let resp: serde_json::Value = client
        .post(url)
        .json(&body)
        .send()?
        .error_for_status()?
        .json()?;
    let result = resp
        .get("result")
        .ok_or_else(|| eyre!("rpc error: {:?}", resp.get("error")))?;
    let gas_str = result
        .get("gasUsed")
        .and_then(|v| v.as_str())
        .unwrap_or("0x0");
    let gas_used = u64::from_str_radix(gas_str.trim_start_matches("0x"), 16).unwrap_or(0);
    let tx_count = result
        .get("transactions")
        .and_then(|v| v.as_array())
        .map(|a| a.len())
        .unwrap_or(0);
    Ok((gas_used, tx_count, tx_count))
}

fn build_custom_genesis(base_genesis: &Path, dest: &Path, workload: &Workload) -> eyre::Result<()> {
    let bytes = std::fs::read(base_genesis)
        .map_err(|e| eyre!("read base genesis {}: {e}", base_genesis.display()))?;
    let mut json: serde_json::Value = serde_json::from_slice(&bytes)?;

    let config = json
        .get_mut("chain-config")
        .ok_or_else(|| eyre!("base chain info has no chain-config"))?;
    config["chainId"] = serde_json::Value::Number(workload.chain_id.into());
    let serialized_config = serde_json::to_string(config)?;

    let alloc = json
        .get_mut("genesis")
        .and_then(|genesis| genesis.get_mut("alloc"))
        .and_then(|v| v.as_object_mut())
        .ok_or_else(|| eyre!("base genesis has no alloc object"))?;

    for (addr, balance) in &workload.funded_accounts {
        let key = format!("{:x}", addr);
        let mut entry = serde_json::Map::new();
        entry.insert(
            "balance".into(),
            serde_json::Value::String(format!("0x{:x}", balance)),
        );
        alloc.insert(key, serde_json::Value::Object(entry));
    }
    for c in &workload.deployed_contracts {
        let key = format!("{:x}", c.address);
        let mut entry = serde_json::Map::new();
        entry.insert(
            "balance".into(),
            serde_json::Value::String(format!("0x{:x}", c.balance)),
        );
        entry.insert(
            "code".into(),
            serde_json::Value::String(format!("0x{}", hex::encode(&c.runtime_code))),
        );
        alloc.insert(key, serde_json::Value::Object(entry));
    }

    if let Some(prewarm) = &workload.prewarm_alloc {
        let bal = format!("0x{:x}", prewarm.balance);
        let mut rng = ChaCha20Rng::seed_from_u64(prewarm.seed);
        let mut bytes = [0u8; 20];
        for _ in 0..prewarm.count {
            rng.fill_bytes(&mut bytes);
            let key = hex::encode(bytes);
            let mut entry = serde_json::Map::new();
            entry.insert("balance".into(), serde_json::Value::String(bal.clone()));
            alloc.insert(key, serde_json::Value::Object(entry));
        }
        info!(
            count = prewarm.count,
            "injected prewarm alloc into custom genesis"
        );
    }

    json["genesis"]["serializedChainConfig"] = serialized_config.into();
    std::fs::write(dest, serde_json::to_vec(&json)?)?;
    Ok(())
}

fn encode_l2_batch(txs: &[arb_primitives::ArbTransactionSigned]) -> Vec<u8> {
    let mut out = Vec::new();
    out.push(L2_KIND_BATCH);
    for tx in txs {
        let mut tx_bytes = Vec::new();
        tx_bytes.push(L2_KIND_SIGNED_TX);
        let mut enc = Vec::new();
        tx.encode_2718(&mut enc);
        tx_bytes.extend_from_slice(&enc);
        let len = tx_bytes.len() as u64;
        out.extend_from_slice(&len.to_be_bytes());
        out.extend_from_slice(&tx_bytes);
    }
    out
}

pub(crate) fn write_jwt_secret(path: &Path) -> std::io::Result<()> {
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent)?;
    }
    if path.exists() {
        return Ok(());
    }
    let secret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef";
    std::fs::write(path, secret)
}

fn send_init_message(
    client: &reqwest::blocking::Client,
    url: &str,
    chain_id: u64,
    msg_idx: &mut u64,
) -> eyre::Result<()> {
    let mut payload = vec![0u8; 32];
    let chain_id_bytes = chain_id.to_be_bytes();
    payload[24..].copy_from_slice(&chain_id_bytes);
    payload.push(1u8); // version
    payload.extend_from_slice(&[0u8; 32]); // initial_l1_base_fee = 0
    let body = serde_json::json!({
        "jsonrpc": "2.0",
        "id": *msg_idx,
        "method": "nitroexecution_digestMessage",
        "params": [
            *msg_idx,
            {
                "message": {
                    "header": {
                        "kind": L1_KIND_INIT_MSG,
                        "sender": format!("{:#x}", Address::ZERO),
                        "blockNumber": 0u64,
                        "timestamp": 1_700_000_000u64,
                        "requestId": null,
                        "baseFeeL1": "0",
                    },
                    "l2Msg": B64.encode(&payload),
                },
                "delayedMessagesRead": 0u64,
            },
            serde_json::Value::Null,
        ],
    });
    let _resp: serde_json::Value = client
        .post(url)
        .json(&body)
        .send()?
        .error_for_status()?
        .json()?;
    *msg_idx += 1;
    Ok(())
}

pub(crate) fn wait_for_ready(
    client: &reqwest::blocking::Client,
    url: &str,
    timeout: Duration,
    node: &mut NodeProcess,
) -> eyre::Result<()> {
    let start = Instant::now();
    let body = serde_json::json!({
        "jsonrpc": "2.0",
        "id": 1,
        "method": "eth_blockNumber",
        "params": [],
    });
    while start.elapsed() < timeout {
        ensure!(!INTERRUPTED.load(Ordering::Relaxed), "interrupted");
        if let Some(status) = node.try_wait()? {
            bail!("node exited during startup: {status}");
        }
        if let Ok(resp) = client.post(url).json(&body).send()
            && resp.status().is_success()
            && let Ok(json) = resp.json::<serde_json::Value>()
            && json.get("result").is_some()
        {
            return Ok(());
        }
        thread::sleep(Duration::from_millis(250));
    }
    Err(eyre!(
        "node did not become ready at {url} within {:?}",
        timeout
    ))
}

pub fn install_interrupt_handler() {
    extern "C" fn interrupt(received: c_int) {
        INTERRUPTED.store(true, Ordering::Relaxed);
        // SAFETY: `signal` is async-signal-safe; a second signal then ends the process.
        unsafe { signal(received, SIG_DFL) };
    }
    let handler = interrupt as extern "C" fn(c_int) as sighandler_t;
    // SAFETY: the handler only stores to an atomic and resets its own disposition.
    unsafe {
        signal(SIGINT, handler);
        signal(SIGTERM, handler);
    }
}

pub(crate) struct NodeProcess {
    child: Child,
    log_thread: Option<thread::JoinHandle<()>>,
    stop: Arc<AtomicBool>,
}

impl NodeProcess {
    pub(crate) fn spawn(cfg: &SubprocessConfig) -> eyre::Result<Self> {
        let mut cmd = Command::new(&cfg.binary);
        cmd.args(cfg.args()).envs(cfg.env());
        cmd.stdout(Stdio::piped());
        cmd.stderr(Stdio::piped());
        let mut child = cmd
            .spawn()
            .map_err(|e| eyre!("spawn arb-reth ({}): {e}", cfg.binary.display()))?;
        let stop = Arc::new(AtomicBool::new(false));
        let echo = cfg.stream_node_logs;
        let stdout = child.stdout.take().expect("piped stdout");
        let stderr = child.stderr.take().expect("piped stderr");
        let stop_o = stop.clone();
        let stop_e = stop.clone();
        let log_thread = Some(thread::spawn(move || {
            let stderr_jh = thread::spawn(move || {
                let reader = BufReader::new(stderr);
                for line in reader.lines() {
                    if stop_e.load(Ordering::Relaxed) {
                        return;
                    }
                    if let Ok(l) = line
                        && echo
                    {
                        eprintln!("[arb-reth] {l}");
                    }
                }
            });
            let reader = BufReader::new(stdout);
            for line in reader.lines() {
                if stop_o.load(Ordering::Relaxed) {
                    break;
                }
                if let Ok(l) = line
                    && echo
                {
                    eprintln!("[arb-reth] {l}");
                }
            }
            let _ = stderr_jh.join();
        }));
        Ok(Self {
            child,
            log_thread,
            stop,
        })
    }

    fn pid(&self) -> u32 {
        self.child.id()
    }

    pub(crate) fn try_wait(&mut self) -> std::io::Result<Option<ExitStatus>> {
        self.child.try_wait()
    }

    pub(crate) fn terminate(&mut self, grace: Duration) -> std::io::Result<()> {
        if self.child.try_wait()?.is_none() {
            // SAFETY: `kill` with a pid this process spawned and a valid signal number.
            unsafe { kill(self.child.id() as pid_t, SIGTERM) };
        }
        let deadline = Instant::now() + grace;
        while self.child.try_wait()?.is_none() && Instant::now() < deadline {
            thread::sleep(Duration::from_millis(250));
        }
        if self.child.try_wait()?.is_none() {
            warn!(
                pid = self.child.id(),
                "no exit within {grace:?} of SIGTERM; killing"
            );
        }
        self.shutdown();
        Ok(())
    }

    fn shutdown(&mut self) {
        self.stop.store(true, Ordering::Relaxed);
        let _ = self.child.kill();
        let _ = self.child.wait();
        if let Some(j) = self.log_thread.take() {
            let _ = j.join();
        }
    }
}

impl Drop for NodeProcess {
    fn drop(&mut self) {
        let _ = self.terminate(DROP_GRACE);
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{Bytes, TxKind, U256};
    use arb_executor_tests::helpers::{ONE_GWEI, alice_key, sign_legacy};

    use super::*;

    #[test]
    fn encode_batch_single_tx_roundtrips_to_kind_batch() {
        let tx = sign_legacy(
            421614,
            0,
            ONE_GWEI,
            21_000,
            TxKind::Call(Address::repeat_byte(0x11)),
            U256::from(1u64),
            Bytes::new(),
            alice_key(),
        );
        let bytes = encode_l2_batch(&[tx]);
        assert_eq!(bytes[0], L2_KIND_BATCH);
        // First sub-msg length is bytes 1..9; should be > 0.
        let len = u64::from_be_bytes(bytes[1..9].try_into().unwrap());
        assert!(len > 0);
        // Sub-msg first byte is the L2 kind.
        assert_eq!(bytes[9], L2_KIND_SIGNED_TX);
    }

    #[test]
    fn encode_batch_empty_yields_only_kind_byte() {
        let bytes = encode_l2_batch(&[]);
        assert_eq!(bytes, vec![L2_KIND_BATCH]);
    }

    #[test]
    fn command_line_hides_the_datadir_only() {
        let mut config = SubprocessConfig::new(
            "/opt/arb-reth".into(),
            "genesis/robinhood-mainnet.json".into(),
            "/mnt/nvme2/rh/reth".into(),
        );
        config.arbos_version = None;
        let command = config.command_line();
        assert!(
            command.starts_with("ARB_FLUSH_INTERVAL=128 arb-reth node"),
            "{command}"
        );
        assert!(
            command.contains("--chain genesis/robinhood-mainnet.json"),
            "{command}"
        );
        assert!(
            command.contains("--authrpc.jwtsecret <datadir>/jwt.hex"),
            "{command}"
        );
        assert!(!command.contains("/mnt"), "{command}");
        config.arbos_version = Some(60);
        assert!(
            config
                .command_line()
                .contains("ARB_INITIAL_ARBOS_VERSION=60")
        );
    }

    #[test]
    fn jwt_secret_written() {
        let dir = tempfile::tempdir().unwrap();
        let p = dir.path().join("jwt.hex");
        write_jwt_secret(&p).unwrap();
        assert!(p.exists());
        let s = std::fs::read_to_string(&p).unwrap();
        assert_eq!(s.len(), 64);
    }
}
