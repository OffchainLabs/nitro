// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_primitives::{B256, keccak256};
use arb_chainspec::arbos_version::ARBOS_VERSION_30;
use arb_test_utils::ArbosHarness;
use arbos::{blockhash::l1_block_hash, header::database_slot_reader};

fn hash_n(n: u64) -> B256 {
    let mut buf = [0u8; 32];
    buf[24..32].copy_from_slice(&n.to_be_bytes());
    B256::from(buf)
}

fn record(h: &mut ArbosHarness, number: u64) {
    let arb_state = h.arbos_state();
    arb_state
        .blockhashes
        .record_new_l1_block(h.state(), number, hash_n(number), ARBOS_VERSION_30)
        .unwrap();
}

fn l1_block_number(h: &mut ArbosHarness) -> u64 {
    let arb_state = h.arbos_state();
    arb_state.blockhashes.l1_block_number(h.state()).unwrap()
}

fn block_hash(h: &mut ArbosHarness, number: u64) -> Option<B256> {
    l1_block_hash(&database_slot_reader(h.state()), number).unwrap()
}

#[test]
fn empty_blockhashes_have_zero_l1_number_and_no_hashes() {
    let mut h = ArbosHarness::new().initialize();
    assert_eq!(l1_block_number(&mut h), 0);
    assert!(block_hash(&mut h, 0).is_none());
    assert!(block_hash(&mut h, 100).is_none());
}

#[test]
fn record_advances_l1_block_number() {
    let mut h = ArbosHarness::new().initialize();
    record(&mut h, 5);
    assert_eq!(l1_block_number(&mut h), 6);
}

#[test]
fn block_hash_returns_recorded_hash_for_recent_block() {
    let mut h = ArbosHarness::new().initialize();
    record(&mut h, 10);
    assert_eq!(block_hash(&mut h, 10), Some(hash_n(10)));
    assert!(block_hash(&mut h, 11).is_none());
}

#[test]
fn block_hash_outside_256_window_returns_none() {
    let mut h = ArbosHarness::new().initialize();
    record(&mut h, 500);
    assert!(block_hash(&mut h, 0).is_none());
    assert!(block_hash(&mut h, 243).is_none());
    assert_eq!(block_hash(&mut h, 500), Some(hash_n(500)));
}

#[test]
fn record_new_block_fills_gaps_with_derived_hashes() {
    let mut h = ArbosHarness::new().initialize();
    record(&mut h, 0);
    record(&mut h, 5);

    assert_eq!(block_hash(&mut h, 5), Some(hash_n(5)));
    let derived = block_hash(&mut h, 2).expect("gap-filled hash present");
    let mut expected_buf = Vec::new();
    expected_buf.extend_from_slice(hash_n(5).as_slice());
    expected_buf.extend_from_slice(&2u64.to_le_bytes());
    assert_eq!(derived, keccak256(&expected_buf));
}

#[test]
fn record_with_lower_number_is_noop() {
    let mut h = ArbosHarness::new().initialize();
    record(&mut h, 100);
    record(&mut h, 50);
    assert_eq!(l1_block_number(&mut h), 101);
}
