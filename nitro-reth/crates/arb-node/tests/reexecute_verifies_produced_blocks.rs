// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::{path::PathBuf, process::Command};

use alloy_primitives::{Address, B256, Bytes, U256, address, b256};
use arb_test_harness::{
    genesis::GenesisBuilder,
    messaging::{
        DepositBuilder, L1Message, L2TxKind, MessageBuilder, SignedL2TxBuilder,
        l2_signing_key_to_address,
    },
    node::{BlockId, ExecutionNode, NodeStartCtx, arbreth::ArbrethProcess},
};
use arbos::{arbos_state::MAX_ARBOS_VERSION_SUPPORTED, l1_pricing::BATCH_POSTER_ADDRESS};
use serde_json::json;

const L1_CHAIN_ID: u64 = 11_155_111;
const L2_CHAIN_ID: u64 = 412_346;
const BLOCKS: u64 = 6;
const SIGNING_KEY: B256 = b256!("d8f2c1b3a4e5f6970a1b2c3d4e5f60718293a4b5c6d7e8f900112233445566ff");
const RECIPIENT: Address = address!("00000000000000000000000000000000000b0b0b");
const DEPOSITOR: Address = address!("00000000000000000000000000000000000d0d0d");
const TIMESTAMP: u64 = 1_700_000_000;
const L1_BASE_FEE: u64 = 30_000_000_000;

fn transfer(nonce: u64) -> SignedL2TxBuilder {
    SignedL2TxBuilder {
        chain_id: L2_CHAIN_ID,
        nonce,
        to: Some(RECIPIENT),
        value: U256::from(1),
        data: Bytes::new(),
        gas_limit: 100_000,
        gas_price: 0,
        max_fee_per_gas: 2_000_000_000,
        max_priority_fee_per_gas: 0,
        access_list: Vec::new(),
        authorization_list: Vec::new(),
        kind: L2TxKind::Eip1559,
        signing_key: SIGNING_KEY,
        l1_block_number: 2,
        timestamp: TIMESTAMP,
        request_id: None,
        sender: BATCH_POSTER_ADDRESS,
        base_fee_l1: L1_BASE_FEE,
    }
}

fn deposit(request_seq: u64) -> DepositBuilder {
    DepositBuilder {
        from: DEPOSITOR,
        to: RECIPIENT,
        amount: U256::from(10u64).pow(U256::from(18u64)),
        l1_block_number: 2,
        timestamp: TIMESTAMP,
        request_seq,
        base_fee_l1: L1_BASE_FEE,
    }
}

fn without_ansi(text: &str) -> String {
    let mut plain = String::with_capacity(text.len());
    let mut chars = text.chars();
    while let Some(c) = chars.next() {
        if c == '\u{1b}' {
            chars.by_ref().find(|&c| c == 'm');
        } else {
            plain.push(c);
        }
    }
    plain
}

#[test]
#[cfg_attr(
    not(feature = "binary-tests"),
    ignore = "requires `--features binary-tests` plus ARB_SPEC_BINARY"
)]
fn re_execute_verifies_blocks_the_node_produced() {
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
    let mut arbreth = ArbrethProcess::start(&ctx).expect("arbreth start");

    for message_index in 1..=BLOCKS {
        let message: L1Message = if message_index % 2 == 1 {
            deposit(message_index).build().expect("deposit")
        } else {
            transfer(message_index / 2 - 1).build().expect("transfer")
        };
        arbreth
            .submit_message(message_index, &message, message_index)
            .expect("digest message");
    }
    let head = arbreth.block(BlockId::Latest).expect("head");
    assert_eq!(head.number, BLOCKS);
    arbreth.stop().expect("graceful stop");

    let re_execute = |args: &[&str]| {
        let output = Command::new(arbreth.binary())
            .arg("re-execute")
            .arg("--chain")
            .arg(arbreth.workdir().join("chain-info.json"))
            .arg("--datadir")
            .arg(arbreth.workdir().join("db"))
            .args(args)
            .output()
            .expect("run arb-reth re-execute");
        let logs = without_ansi(&format!(
            "{}{}",
            String::from_utf8_lossy(&output.stdout),
            String::from_utf8_lossy(&output.stderr)
        ));
        assert!(
            output.status.success(),
            "re-execute {args:?} failed:\n{logs}"
        );
        assert!(
            logs.contains("Re-executed successfully"),
            "re-execute {args:?} did not succeed:\n{logs}"
        );
        logs
    };

    for args in [&[][..], &["--blocks-per-chunk", "2", "--num-tasks", "3"]] {
        let logs = re_execute(args);
        assert!(
            logs.contains(&format!("total_executed_blocks={BLOCKS}")),
            "re-execute {args:?} must run every produced block:\n{logs}"
        );
    }

    let logs = re_execute(&["--from", "3", "--to", "3"]);
    assert!(
        logs.contains("total_executed_blocks=1") && logs.contains("latest_executed_block=Some(3)"),
        "--to must be inclusive:\n{logs}"
    );
}
