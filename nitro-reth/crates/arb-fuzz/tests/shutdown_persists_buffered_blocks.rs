// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Run:
//!   ARB_SPEC_BINARY=$(pwd)/target/debug/arb-reth \
//!     cargo test -p arb-fuzz --test shutdown_persists_buffered_blocks -- --ignored

use std::path::PathBuf;

use alloy_primitives::{Bytes, U256, address};
use arb_fuzz::{
    arbitrary_impls::interop::interop_eoa,
    scaffolding::signed,
    shared_nodes::{FUZZ_L1_CHAIN_ID, FUZZ_L2_CHAIN_ID, fuzz_arbos_version},
};
use arb_test_harness::{
    genesis::GenesisBuilder,
    messaging::MessageBuilder,
    mock_l1::MockL1,
    node::{BlockId, ExecutionNode, NodeStartCtx, arbreth::ArbrethProcess},
};
use serde_json::json;

const BLOCKS_BEFORE_RESTART: u64 = 3;

#[test]
#[ignore]
fn graceful_shutdown_persists_blocks_below_the_flush_interval() {
    let mock = MockL1::start(FUZZ_L1_CHAIN_ID).expect("mock l1");
    let mut genesis = GenesisBuilder::new(FUZZ_L2_CHAIN_ID, fuzz_arbos_version())
        .build()
        .expect("genesis build");
    genesis
        .get_mut("alloc")
        .and_then(|alloc| alloc.as_object_mut())
        .expect("alloc object")
        .insert(
            format!("0x{:x}", interop_eoa()),
            json!({ "balance": "0xd3c21bcecceda1000000" }),
        );
    let ctx = NodeStartCtx {
        binary: None,
        l2_chain_id: FUZZ_L2_CHAIN_ID,
        l1_chain_id: FUZZ_L1_CHAIN_ID,
        mock_l1_rpc: mock.rpc_url(),
        genesis,
        jwt_hex: String::new(),
        workdir: PathBuf::new(),
        http_port: 0,
        authrpc_port: 0,
    };
    let mut arbreth = ArbrethProcess::start(&ctx).expect("arbreth start");

    let recipient = address!("00000000000000000000000000000000000b0b0b");
    for nonce in 0..BLOCKS_BEFORE_RESTART {
        let transfer = signed(nonce, Some(recipient), Bytes::new(), U256::from(1), 100_000)
            .build()
            .expect("transfer");
        let message_index = nonce + 1;
        arbreth
            .submit_message(message_index, &transfer, message_index)
            .expect("digest message");
    }
    let head_before = arbreth.block(BlockId::Latest).expect("head before restart");

    arbreth.restart().expect("graceful restart");

    let head_after = arbreth.block(BlockId::Latest).expect("head after restart");
    assert_eq!(head_after.number, head_before.number);
    assert_eq!(head_after.hash, head_before.hash);
    std::mem::forget(mock);
}
