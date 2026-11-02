// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::{path::PathBuf, time::Duration};

use alloy_primitives::{Address, B256, Bytes, U256, address, b256, keccak256};
use arb_test_harness::{
    genesis::GenesisBuilder,
    messaging::{L2TxKind, MessageBuilder, SignedL2TxBuilder, l2_signing_key_to_address},
    node::{BlockId, ExecutionNode, NodeStartCtx, arbreth::ArbrethProcess},
    rpc::JsonRpcClient,
};
use arbos::{arbos_state::MAX_ARBOS_VERSION_SUPPORTED, l1_pricing::BATCH_POSTER_ADDRESS};
use jsonrpsee::{
    core::client::{Subscription, SubscriptionClientT},
    rpc_params,
    ws_client::{WsClient, WsClientBuilder},
};
use serde_json::{Value, json};
use tokio::runtime::Runtime;

const L1_CHAIN_ID: u64 = 11_155_111;
const L2_CHAIN_ID: u64 = 412_346;
const SIGNING_KEY: B256 = b256!("5a1f0e7c3b2d4e6f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f7");
const ARB_SYS: Address = address!("0000000000000000000000000000000000000064");
const RECIPIENT: Address = address!("00000000000000000000000000000000000b0b0b");
const NOTIFICATION_TIMEOUT: Duration = Duration::from_secs(10);

fn transaction(nonce: u64, to: Address, data: Bytes) -> SignedL2TxBuilder {
    SignedL2TxBuilder {
        chain_id: L2_CHAIN_ID,
        nonce,
        to: Some(to),
        value: U256::from(1),
        data,
        gas_limit: 10_000_000,
        gas_price: 0,
        max_fee_per_gas: 2_000_000_000,
        max_priority_fee_per_gas: 0,
        access_list: Vec::new(),
        authorization_list: Vec::new(),
        kind: L2TxKind::Eip1559,
        signing_key: SIGNING_KEY,
        l1_block_number: 2,
        timestamp: 1_700_000_000,
        request_id: None,
        sender: BATCH_POSTER_ADDRESS,
        base_fee_l1: 30_000_000_000,
    }
}

/// A withdrawal makes ArbSys emit logs, so the block has logs to remove on a reorg.
fn withdrawal(nonce: u64) -> SignedL2TxBuilder {
    let mut data = keccak256("withdrawEth(address)")[..4].to_vec();
    data.extend_from_slice(B256::left_padding_from(RECIPIENT.as_slice()).as_slice());
    transaction(nonce, ARB_SYS, data.into())
}

fn transfer(nonce: u64) -> SignedL2TxBuilder {
    transaction(nonce, RECIPIENT, Bytes::new())
}

fn submit(arbreth: &mut ArbrethProcess, message_index: u64, tx: SignedL2TxBuilder) {
    let message = tx.build().expect("build message");
    arbreth
        .submit_message(message_index, &message, message_index)
        .expect("digest message");
}

struct Subscriptions {
    _client: WsClient,
    heads: Subscription<Value>,
    logs: Subscription<Value>,
}

impl Subscriptions {
    fn open(runtime: &Runtime, ws_url: &str) -> Self {
        runtime.block_on(async {
            let client = WsClientBuilder::default()
                .build(ws_url)
                .await
                .expect("connect ws");
            let heads = client
                .subscribe("eth_subscribe", rpc_params!["newHeads"], "eth_unsubscribe")
                .await
                .expect("subscribe newHeads");
            let logs = client
                .subscribe(
                    "eth_subscribe",
                    rpc_params!["logs", json!({})],
                    "eth_unsubscribe",
                )
                .await
                .expect("subscribe logs");
            Self {
                _client: client,
                heads,
                logs,
            }
        })
    }

    fn next_head(&mut self, runtime: &Runtime) -> (u64, B256) {
        let head = next(runtime, &mut self.heads, "newHeads");
        (hex_u64(&head["number"]), hex_b256(&head["hash"]))
    }

    /// Returns each of the next `count` logs as its block number and `removed` flag.
    fn next_logs(&mut self, runtime: &Runtime, count: usize) -> Vec<(u64, bool)> {
        (0..count)
            .map(|_| {
                let log = next(runtime, &mut self.logs, "logs");
                (
                    hex_u64(&log["blockNumber"]),
                    log["removed"].as_bool().expect("removed flag"),
                )
            })
            .collect()
    }
}

fn next(runtime: &Runtime, subscription: &mut Subscription<Value>, name: &str) -> Value {
    runtime.block_on(async {
        tokio::time::timeout(NOTIFICATION_TIMEOUT, subscription.next())
            .await
            .unwrap_or_else(|_| panic!("no {name} notification within {NOTIFICATION_TIMEOUT:?}"))
            .unwrap_or_else(|| panic!("{name} subscription closed"))
            .unwrap_or_else(|err| panic!("{name} notification: {err}"))
    })
}

fn hex_u64(value: &Value) -> u64 {
    let hex = value.as_str().expect("hex string");
    u64::from_str_radix(hex.trim_start_matches("0x"), 16).expect("hex u64")
}

fn hex_b256(value: &Value) -> B256 {
    value.as_str().expect("hex string").parse().expect("hash")
}

fn log_count(rpc: &JsonRpcClient, block: u64) -> usize {
    let block = format!("{block:#x}");
    rpc.call(
        "eth_getLogs",
        json!([{ "fromBlock": block, "toBlock": block }]),
    )
    .expect("eth_getLogs")
    .as_array()
    .expect("log array")
    .len()
}

fn full_transaction_count(rpc: &JsonRpcClient, block: u64) -> usize {
    rpc.call("eth_getBlockByNumber", json!([format!("{block:#x}"), true]))
        .expect("eth_getBlockByNumber")["transactions"]
        .as_array()
        .expect("transaction array")
        .len()
}

fn logs_of(block: u64, removed: bool, count: usize) -> Vec<(u64, bool)> {
    vec![(block, removed); count]
}

#[test]
#[cfg_attr(
    not(feature = "binary-tests"),
    ignore = "requires `--features binary-tests` plus ARB_SPEC_BINARY"
)]
fn subscribers_see_produced_blocks_and_reorgs() {
    let mut genesis = GenesisBuilder::new(L2_CHAIN_ID, MAX_ARBOS_VERSION_SUPPORTED)
        .build()
        .expect("genesis build");
    genesis
        .get_mut("alloc")
        .and_then(|alloc| alloc.as_object_mut())
        .expect("alloc object")
        .insert(
            format!("0x{:x}", l2_signing_key_to_address(SIGNING_KEY)),
            json!({ "balance": "0xd3c21bcecceda1000000" }),
        );
    let ctx = NodeStartCtx {
        binary: None,
        l2_chain_id: L2_CHAIN_ID,
        l1_chain_id: L1_CHAIN_ID,
        mock_l1_rpc: String::new(),
        genesis,
        jwt_hex: String::new(),
        workdir: PathBuf::new(),
        http_port: 0,
        authrpc_port: 0,
    };
    let runtime = Runtime::new().expect("tokio runtime");
    let mut arbreth = ArbrethProcess::start(&ctx).expect("arbreth start");
    let rpc = JsonRpcClient::new(arbreth.rpc_url());
    let mut subscriptions = Subscriptions::open(&runtime, arbreth.ws_url());

    // Each block's number equals its message index.
    let mut hashes = vec![B256::ZERO];
    for block in 1..=4 {
        submit(&mut arbreth, block, withdrawal(block - 1));
        let (number, hash) = subscriptions.next_head(&runtime);
        assert_eq!(number, block);
        hashes.push(hash);
    }
    let unflushed_transactions = full_transaction_count(&rpc, 1);
    assert!(unflushed_transactions > 0);
    let logs_per_block: Vec<usize> = (0..=4).map(|block| log_count(&rpc, block)).collect();
    assert!(logs_per_block[1..].iter().all(|&count| count > 0));
    let produced: Vec<_> = (1..=4)
        .flat_map(|block| logs_of(block, false, logs_per_block[block as usize]))
        .collect();
    assert_eq!(subscriptions.next_logs(&runtime, produced.len()), produced);

    // arb-reth writes blocks to disk in batches, so block 4 is still only in memory.
    arbreth.reorg(4).expect("reorg to block 3");
    assert_eq!(subscriptions.next_head(&runtime), (3, hashes[3]));
    let mut expected = logs_of(4, true, logs_per_block[4]);
    expected.extend(logs_of(3, false, logs_per_block[3]));
    assert_eq!(subscriptions.next_logs(&runtime, expected.len()), expected);

    submit(&mut arbreth, 4, transfer(3));
    let (number, hash) = subscriptions.next_head(&runtime);
    assert_eq!(number, 4);
    assert_ne!(hash, hashes[4]);

    // A graceful restart flushes every block, so the next reorg loads the dropped blocks from disk.
    arbreth.restart().expect("graceful restart");
    let mut subscriptions = Subscriptions::open(&runtime, arbreth.ws_url());
    assert_eq!(
        full_transaction_count(&rpc, 1),
        unflushed_transactions,
        "an unflushed block lists the same transactions as a flushed one"
    );
    let block_4_logs = log_count(&rpc, 4);
    arbreth.reorg(3).expect("reorg to block 2");
    assert_eq!(subscriptions.next_head(&runtime), (2, hashes[2]));
    let mut expected = logs_of(3, true, logs_per_block[3]);
    expected.extend(logs_of(4, true, block_4_logs));
    expected.extend(logs_of(2, false, logs_per_block[2]));
    assert_eq!(subscriptions.next_logs(&runtime, expected.len()), expected);

    submit(&mut arbreth, 3, transfer(2));
    assert_eq!(subscriptions.next_head(&runtime).0, 3);
    assert_eq!(
        arbreth.block(BlockId::Latest).expect("head").number,
        3,
        "the node serves RPC after both reorgs"
    );
}
