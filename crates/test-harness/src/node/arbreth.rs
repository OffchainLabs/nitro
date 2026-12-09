// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::{
    collections::BTreeMap,
    fs::{File, OpenOptions},
    path::{Path, PathBuf},
    process::{Child, Command, Stdio},
    sync::atomic::{AtomicU16, Ordering},
    time::{Duration, Instant},
};

use alloy_primitives::{Address, B256, Bytes, U256};
use serde_json::{Value, json};

use super::common::{
    arb_receipt_fields, block_from_json, free_tcp_port, json_to_b256, json_to_bytes, json_to_u64,
    json_to_u256, parse_b256, receipt_from_json, tail, tx_request_to_json,
};
use crate::{
    Result,
    error::HarnessError,
    genesis::genesis_from_fixture,
    messaging::L1Message,
    node::{
        ArbReceiptFields, Block, BlockId, ExecutionNode, NodeKind, NodeStartCtx, TxReceipt,
        TxRequest,
    },
    rpc::JsonRpcClient,
};

const ARB_BINARY_ENV: &str = "ARB_SPEC_BINARY";
const STARTUP_TIMEOUT: Duration = Duration::from_secs(30);
const SHUTDOWN_TIMEOUT: Duration = Duration::from_secs(60);

static NEXT_PORT: AtomicU16 = AtomicU16::new(38545);

pub struct ArbrethProcess {
    rpc_url: String,
    ws_url: String,
    rpc: JsonRpcClient,
    workdir: PathBuf,
    binary: String,
    arguments: Vec<String>,
    child: Option<Child>,
}

impl ArbrethProcess {
    pub fn start(ctx: &NodeStartCtx) -> Result<Self> {
        crate::node::reaper::reap_orphan_arbreth();
        let binary = match &ctx.binary {
            Some(b) => b.clone(),
            None => std::env::var(ARB_BINARY_ENV).map_err(|_| HarnessError::MissingEnv {
                name: ARB_BINARY_ENV,
            })?,
        };

        let workdir = if ctx.workdir.as_os_str().is_empty() {
            std::env::temp_dir().join(format!(
                "arb-harness-arbreth-{}-{}",
                std::process::id(),
                NEXT_PORT.fetch_add(0, Ordering::SeqCst)
            ))
        } else {
            ctx.workdir.clone()
        };
        if workdir.exists() {
            let _ = std::fs::remove_dir_all(&workdir);
        }
        std::fs::create_dir_all(&workdir).map_err(HarnessError::Io)?;

        let (chain_info, genesis) = genesis_from_fixture(ctx.genesis.clone(), ctx.l2_chain_id)?;
        let chain_path = workdir.join("chain-info.json");
        let genesis_path = workdir.join("genesis.json");
        std::fs::write(&chain_path, serde_json::to_vec_pretty(&chain_info)?)?;
        std::fs::write(&genesis_path, serde_json::to_vec_pretty(&genesis)?)?;

        let jwt_path = workdir.join("jwt.hex");
        let jwt_hex = if ctx.jwt_hex.is_empty() {
            hex::encode([0u8; 32])
        } else {
            ctx.jwt_hex.clone()
        };
        std::fs::write(&jwt_path, &jwt_hex).map_err(HarnessError::Io)?;

        let http_port = if ctx.http_port == 0 {
            free_tcp_port(&NEXT_PORT)?
        } else {
            ctx.http_port
        };
        let auth_port = if ctx.authrpc_port == 0 {
            free_tcp_port(&NEXT_PORT)?
        } else {
            ctx.authrpc_port
        };
        let ws_port = free_tcp_port(&NEXT_PORT)?;

        let datadir = workdir.join("db");
        let arguments = vec![
            "node".to_string(),
            format!("--chain={}", chain_path.display()),
            format!("--genesis={}", genesis_path.display()),
            format!("--datadir={}", datadir.display()),
            "--http".to_string(),
            "--http.addr=127.0.0.1".to_string(),
            format!("--http.port={http_port}"),
            "--http.api=eth,web3,net,debug".to_string(),
            "--ws".to_string(),
            "--ws.addr=127.0.0.1".to_string(),
            format!("--ws.port={ws_port}"),
            "--ws.api=eth".to_string(),
            "--authrpc.addr=127.0.0.1".to_string(),
            format!("--authrpc.port={auth_port}"),
            format!("--authrpc.jwtsecret={}", jwt_path.display()),
            "--disable-discovery".to_string(),
            "--port=0".to_string(),
            "--db.exclusive=true".to_string(),
            "--db.sync-mode=safe-no-sync".to_string(),
            // Tests use HTTP and WS only; disabling IPC avoids the fixed /tmp/reth.ipc
            // socket colliding when instances run concurrently.
            "--ipcdisable".to_string(),
        ];

        let rpc_url = format!("http://127.0.0.1:{http_port}");
        let rpc = JsonRpcClient::new(rpc_url.clone()).with_timeout(Duration::from_secs(60));
        let mut process = Self {
            rpc_url,
            ws_url: format!("ws://127.0.0.1:{ws_port}"),
            rpc,
            workdir,
            binary,
            arguments,
            child: None,
        };
        process.launch()?;
        Ok(process)
    }

    pub fn ws_url(&self) -> &str {
        &self.ws_url
    }

    /// Sends no new messages, so the head rolls back to the block before `first_message_to_add`.
    pub fn reorg(&mut self, first_message_to_add: u64) -> Result<()> {
        self.rpc.call(
            "nitroexecution_reorg",
            json!([first_message_to_add, [], []]),
        )?;
        Ok(())
    }

    pub fn workdir(&self) -> &Path {
        &self.workdir
    }

    pub fn binary(&self) -> &str {
        &self.binary
    }

    pub fn restart(&mut self) -> Result<()> {
        self.stop()?;
        self.launch()
    }

    pub fn stop(&mut self) -> Result<()> {
        let Some(mut child) = self.child.take() else {
            return Ok(());
        };
        let status = Command::new("kill")
            .arg("-TERM")
            .arg(child.id().to_string())
            .status()
            .map_err(HarnessError::Io)?;
        if !status.success() {
            return Err(HarnessError::Rpc(format!("kill -TERM failed: {status}")));
        }
        let deadline = Instant::now() + SHUTDOWN_TIMEOUT;
        while child.try_wait().map_err(HarnessError::Io)?.is_none() {
            if Instant::now() >= deadline {
                return Err(HarnessError::Rpc(format!(
                    "arbreth did not exit within {SHUTDOWN_TIMEOUT:?} of SIGTERM"
                )));
            }
            std::thread::sleep(Duration::from_millis(100));
        }
        Ok(())
    }

    fn launch(&mut self) -> Result<()> {
        let stdout_path = self.workdir.join("stdout.log");
        let stderr_path = self.workdir.join("stderr.log");
        let child = Command::new(&self.binary)
            .env(
                "RUST_LOG",
                std::env::var("ARB_HARNESS_RUST_LOG")
                    .unwrap_or_else(|_| "info,block_producer=warn".to_string()),
            )
            .args(&self.arguments)
            .stdout(Stdio::from(append_log(&stdout_path)?))
            .stderr(Stdio::from(append_log(&stderr_path)?))
            .spawn()
            .map_err(|err| HarnessError::Rpc(format!("spawn arbreth at {}: {err}", self.binary)))?;
        self.child = Some(child);

        let deadline = Instant::now() + STARTUP_TIMEOUT;
        if let Err(err) = self.rpc.call_with_retry("eth_chainId", json!([]), deadline) {
            let stderr_tail = std::fs::read_to_string(&stderr_path).unwrap_or_default();
            return Err(HarnessError::Rpc(format!(
                "arbreth at {} did not respond within {:?}: {err}; stderr_tail:\n{}",
                self.rpc_url,
                STARTUP_TIMEOUT,
                tail(&stderr_tail, 4096)
            )));
        }
        Ok(())
    }
}

fn append_log(path: &Path) -> Result<File> {
    OpenOptions::new()
        .create(true)
        .append(true)
        .open(path)
        .map_err(HarnessError::Io)
}

impl ExecutionNode for ArbrethProcess {
    fn kind(&self) -> NodeKind {
        NodeKind::Arbreth
    }

    fn rpc_url(&self) -> &str {
        &self.rpc_url
    }

    fn submit_message(
        &mut self,
        idx: u64,
        msg: &L1Message,
        delayed_messages_read: u64,
    ) -> Result<()> {
        let params = json!([
            idx,
            {
                "message": {
                    "header": &msg.header,
                    "l2Msg": &msg.l2_msg,
                },
                "delayedMessagesRead": delayed_messages_read,
            },
            Value::Null,
        ]);
        self.rpc.call("nitroexecution_digestMessage", params)?;
        Ok(())
    }

    fn block(&self, id: BlockId) -> Result<Block> {
        let v = self
            .rpc
            .call("eth_getBlockByNumber", json!([id.to_rpc(), false]))?;
        block_from_json(&v)
    }

    fn receipt(&self, tx: B256) -> Result<TxReceipt> {
        let v = self
            .rpc
            .call("eth_getTransactionReceipt", json!([format!("{tx:#x}")]))?;
        receipt_from_json(&v)
    }

    fn arb_receipt(&self, tx: B256) -> Result<ArbReceiptFields> {
        let v = self
            .rpc
            .call("eth_getTransactionReceipt", json!([format!("{tx:#x}")]))?;
        Ok(arb_receipt_fields(&v))
    }

    fn storage(&self, addr: Address, slot: B256, at: BlockId) -> Result<B256> {
        let v = self.rpc.call(
            "eth_getStorageAt",
            json!([format!("{addr:#x}"), format!("{slot:#x}"), at.to_rpc()]),
        )?;
        json_to_b256(&v)
    }

    fn balance(&self, addr: Address, at: BlockId) -> Result<U256> {
        let v = self
            .rpc
            .call("eth_getBalance", json!([format!("{addr:#x}"), at.to_rpc()]))?;
        json_to_u256(&v)
    }

    fn nonce(&self, addr: Address, at: BlockId) -> Result<u64> {
        let v = self.rpc.call(
            "eth_getTransactionCount",
            json!([format!("{addr:#x}"), at.to_rpc()]),
        )?;
        json_to_u64(&v)
    }

    fn code(&self, addr: Address, at: BlockId) -> Result<Bytes> {
        let v = self
            .rpc
            .call("eth_getCode", json!([format!("{addr:#x}"), at.to_rpc()]))?;
        json_to_bytes(&v)
    }

    fn eth_call(&self, tx: TxRequest, at: BlockId) -> Result<Bytes> {
        let v = self
            .rpc
            .call("eth_call", json!([tx_request_to_json(&tx), at.to_rpc()]))?;
        json_to_bytes(&v)
    }

    fn debug_storage_range(&self, addr: Address, at: BlockId) -> Result<BTreeMap<B256, B256>> {
        let block = self.block(at.clone())?;
        let v = self.rpc.call(
            "debug_storageRangeAt",
            json!([
                format!("{:#x}", block.hash),
                0,
                format!("{addr:#x}"),
                format!("{:#x}", B256::ZERO),
                u32::MAX,
            ]),
        )?;
        let mut out = BTreeMap::new();
        if let Some(map) = v.get("storage").and_then(|s| s.as_object()) {
            for entry in map.values() {
                let key = entry.get("key").and_then(|x| x.as_str());
                let val = entry.get("value").and_then(|x| x.as_str());
                if let (Some(k), Some(v)) = (key, val) {
                    let k = parse_b256(k)?;
                    let v = parse_b256(v)?;
                    out.insert(k, v);
                }
            }
        }
        Ok(out)
    }

    fn shutdown(self: Box<Self>) -> Result<()> {
        let _ = self;
        Ok(())
    }
}

impl Drop for ArbrethProcess {
    fn drop(&mut self) {
        if let Some(mut child) = self.child.take() {
            let _ = child.kill();
            let _ = child.wait();
        }
        if std::env::var("ARB_HARNESS_KEEP_WORKDIR").is_err() {
            let _ = std::fs::remove_dir_all(&self.workdir);
        }
    }
}
