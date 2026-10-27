// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::path::PathBuf;

use alloy_primitives::{Address, B256, Bytes, U256, address, b256};
use arb_test_harness::{
    genesis::GenesisBuilder,
    messaging::{L2TxKind, MessageBuilder, SignedL2TxBuilder, l2_signing_key_to_address},
    mock_l1::MockL1,
    node::{BlockId, ExecutionNode, NodeStartCtx, arbreth::ArbrethProcess},
};
use arbos::{arbos_state::MAX_ARBOS_VERSION_SUPPORTED, l1_pricing::BATCH_POSTER_ADDRESS};
use serde_json::json;

const L1_CHAIN_ID: u64 = 11_155_111;
const L2_CHAIN_ID: u64 = 412_346;
const BLOCKS_BEFORE_RESTART: u64 = 3;
const SIGNING_KEY: B256 = b256!("d8f2c1b3a4e5f6970a1b2c3d4e5f60718293a4b5c6d7e8f900112233445566ff");
const RECIPIENT: Address = address!("00000000000000000000000000000000000b0b0b");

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
        timestamp: 1_700_000_000,
        request_id: None,
        sender: BATCH_POSTER_ADDRESS,
        base_fee_l1: 30_000_000_000,
    }
}

#[test]
#[cfg_attr(
    not(feature = "spec-binary"),
    ignore = "requires `--features spec-binary` plus ARB_SPEC_BINARY"
)]
fn graceful_shutdown_persists_blocks_below_the_flush_interval() {
    let mock = MockL1::start(L1_CHAIN_ID).expect("mock l1");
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
        mock_l1_rpc: mock.rpc_url(),
        genesis,
        jwt_hex: String::new(),
        workdir: PathBuf::new(),
        http_port: 0,
        authrpc_port: 0,
    };
    let mut arbreth = ArbrethProcess::start(&ctx).expect("arbreth start");

    for nonce in 0..BLOCKS_BEFORE_RESTART {
        let message = transfer(nonce).build().expect("transfer");
        let message_index = nonce + 1;
        arbreth
            .submit_message(message_index, &message, message_index)
            .expect("digest message");
    }
    let head_before = arbreth.block(BlockId::Latest).expect("head before restart");
    assert_eq!(head_before.number, BLOCKS_BEFORE_RESTART);

    arbreth.restart().expect("graceful restart");

    let head_after = arbreth.block(BlockId::Latest).expect("head after restart");
    assert_eq!(head_after.number, head_before.number);
    assert_eq!(head_after.hash, head_before.hash);
    std::mem::forget(mock);
}
