// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::{cell::RefCell, collections::HashMap};

use alloy_consensus::Header;
use alloy_primitives::{Address, B64, B256, Bloom, U256};
use arb_storage::ARBOS_STATE_ADDRESS;
use arbos::{
    header::{
        ArbHeaderInfo, ExecutionOutcome, ParentBlock, block_send_root,
        compute_arbos_mixhash, derive_arb_header_info, derive_next_block,
        extract_arbos_version_from_mix_hash, extract_l1_block_number_from_mix_hash,
        extract_send_count_from_mix_hash, extract_send_root_from_header_extra, finalize_header,
        merkle_root_from_partials, provisional_header, read_arbos_version, read_l2_base_fee,
        read_l2_per_block_gas_limit, read_storage_hash, read_storage_u64_be,
    },
    types::L1IncomingMessageHeader,
};

#[test]
fn mixhash_roundtrips_all_three_fields() {
    let mix = compute_arbos_mixhash(0x1122334455667788, 0xAABBCCDDEEFF0011, 30, false);
    assert_eq!(extract_send_count_from_mix_hash(mix), 0x1122334455667788);
    assert_eq!(
        extract_l1_block_number_from_mix_hash(mix),
        0xAABBCCDDEEFF0011
    );
    assert_eq!(extract_arbos_version_from_mix_hash(mix), 30);
}

#[test]
fn mixhash_is_zero_for_zero_inputs() {
    let mix = compute_arbos_mixhash(0, 0, 0, false);
    assert_eq!(mix, B256::ZERO);
}

#[test]
fn mixhash_layout_is_big_endian_send_count_first() {
    let mix = compute_arbos_mixhash(1, 0, 0, false);
    assert_eq!(mix.0[0..8], [0, 0, 0, 0, 0, 0, 0, 1]);
    assert_eq!(mix.0[8..16], [0u8; 8]);
    assert_eq!(mix.0[16..24], [0u8; 8]);
    assert_eq!(mix.0[24..32], [0u8; 8]);
}

#[test]
fn mixhash_collect_tips_sets_byte_25() {
    let mix = compute_arbos_mixhash(1, 2, 60, true);
    assert_eq!(mix.0[25], 1);
}

#[test]
fn mixhash_collect_tips_false_clears_byte_25() {
    let mix = compute_arbos_mixhash(1, 2, 60, false);
    assert_eq!(mix.0[25], 0);
}

#[test]
fn mixhash_old_arbos_version_9_ignores_collect_tips_flag() {
    use arb_chainspec::arbos_version::ARBOS_VERSION_COLLECT_TIPS_OLD;
    let mix = compute_arbos_mixhash(0, 0, ARBOS_VERSION_COLLECT_TIPS_OLD, true);
    assert_eq!(mix.0[25], 0);
}

#[test]
fn extract_send_root_shorter_than_32_returns_zero() {
    assert_eq!(extract_send_root_from_header_extra(&[]), B256::ZERO);
    assert_eq!(extract_send_root_from_header_extra(&[0xFF; 31]), B256::ZERO);
}

#[test]
fn extract_send_root_uses_first_32_bytes_only() {
    let mut extra = vec![0u8; 64];
    extra[0..32].copy_from_slice(&[0xAB; 32]);
    extra[32..64].copy_from_slice(&[0xCD; 32]);
    assert_eq!(
        extract_send_root_from_header_extra(&extra),
        B256::repeat_byte(0xAB)
    );
}

#[test]
fn compute_mix_hash_via_arb_header_info() {
    let info = ArbHeaderInfo {
        send_root: B256::ZERO,
        send_count: 42,
        l1_block_number: 100,
        arbos_format_version: 30,
        collect_tips: false,
    };
    let mix = info.compute_mix_hash();
    assert_eq!(mix, compute_arbos_mixhash(42, 100, 30, false));
}

#[test]
fn arbos_state_address_has_expected_bytes() {
    let bytes = ARBOS_STATE_ADDRESS.0;
    assert_eq!(bytes[0], 0xA4);
    assert_eq!(bytes[1], 0xB0);
    assert_eq!(bytes[2], 0x5F);
    for b in &bytes[3..] {
        assert_eq!(*b, 0xFF);
    }
}

#[derive(Default)]
struct MockStorage {
    map: RefCell<HashMap<(Address, B256), U256>>,
}

impl MockStorage {
    fn set(&self, addr: Address, slot: B256, value: U256) {
        self.map.borrow_mut().insert((addr, slot), value);
    }
    fn reader(
        &self,
    ) -> impl Fn(Address, B256) -> Result<Option<U256>, std::convert::Infallible> + '_ {
        |addr, slot| Ok(self.map.borrow().get(&(addr, slot)).copied())
    }
}

#[test]
fn read_storage_u64_be_returns_last_8_bytes() {
    let s = MockStorage::default();
    let addr = Address::ZERO;
    let slot = B256::ZERO;
    s.set(addr, slot, U256::from(0x1234567890ABCDEFu64));
    assert_eq!(
        read_storage_u64_be(&s.reader(), addr, slot).unwrap(),
        Some(0x1234567890ABCDEF)
    );
}

#[test]
fn read_storage_u64_be_returns_none_if_unset() {
    let s = MockStorage::default();
    assert_eq!(
        read_storage_u64_be(&s.reader(), Address::ZERO, B256::ZERO).unwrap(),
        None
    );
}

#[test]
fn read_storage_hash_converts_u256_to_b256() {
    let s = MockStorage::default();
    let addr = Address::ZERO;
    let slot = B256::ZERO;
    s.set(addr, slot, U256::from_be_slice(&[0xAA; 32]));
    assert_eq!(
        read_storage_hash(&s.reader(), addr, slot).unwrap(),
        Some(B256::repeat_byte(0xAA))
    );
}

#[test]
fn merkle_root_size_zero_is_zero_hash() {
    let s = MockStorage::default();
    assert_eq!(
        merkle_root_from_partials(&s.reader(), Address::ZERO, &[], 0).unwrap(),
        Some(B256::ZERO)
    );
}

#[test]
fn derive_arb_header_info_reads_version_from_storage() {
    let s = MockStorage::default();
    let reader = s.reader();
    let version = 30u64;
    let slot = {
        use alloy_primitives::keccak256;
        let key = [0u8; 32];
        let mut preimage = Vec::new();
        preimage.extend_from_slice(&key[..31]);
        let h = keccak256(&preimage);
        let mut mapped = [0u8; 32];
        mapped[..31].copy_from_slice(&h.0[..31]);
        mapped[31] = key[31];
        B256::from(mapped)
    };
    s.set(ARBOS_STATE_ADDRESS, slot, U256::from(version));
    let info = derive_arb_header_info(&reader, arbos::l1_pricing::BATCH_POSTER_ADDRESS)
        .unwrap()
        .expect("some");
    assert_eq!(info.arbos_format_version, version);
    assert_eq!(info.send_count, 0);
    assert_eq!(info.l1_block_number, 0);
    assert_eq!(info.send_root, B256::ZERO);
}

/// Root-level ArbOS slot for `offset` (`keccak256([0;31]) || offset`).
fn root_slot(offset: u8) -> B256 {
    use alloy_primitives::keccak256;
    let h = keccak256([0u8; 31]);
    let mut mapped = [0u8; 32];
    mapped[..31].copy_from_slice(&h.0[..31]);
    mapped[31] = offset;
    B256::from(mapped)
}

#[test]
fn derive_collect_tips_excluded_for_non_batch_poster_coinbase() {
    let s = MockStorage::default();
    s.set(ARBOS_STATE_ADDRESS, root_slot(0), U256::from(60u64)); // version
    s.set(ARBOS_STATE_ADDRESS, root_slot(11), U256::from(1u64)); // collectTips enabled
    let reader = s.reader();

    let on = derive_arb_header_info(&reader, arbos::l1_pricing::BATCH_POSTER_ADDRESS)
        .unwrap()
        .expect("some");
    assert!(
        on.collect_tips,
        "a batch-poster block collects tips when enabled"
    );

    let off = derive_arb_header_info(&reader, Address::ZERO)
        .unwrap()
        .expect("some");
    assert!(
        !off.collect_tips,
        "a non-batch-poster block never collects tips"
    );
}

#[test]
fn header_reads_propagate_backing_store_errors() {
    // A backing-store failure must propagate, never be swallowed into a
    // default/None that would read as a wrong (zero) header field.
    let failing = |_a: Address, _s: B256| -> Result<Option<U256>, &'static str> { Err("db down") };
    assert_eq!(
        read_storage_u64_be(&failing, Address::ZERO, B256::ZERO),
        Err("db down")
    );
    assert_eq!(read_l2_base_fee(&failing), Err("db down"));
    assert_eq!(
        derive_arb_header_info(&failing, arbos::l1_pricing::BATCH_POSTER_ADDRESS).err(),
        Some("db down")
    );
}

#[test]
fn read_arbos_version_returns_none_when_missing() {
    let s = MockStorage::default();
    assert_eq!(read_arbos_version(&s.reader()).unwrap(), None);
}

#[test]
fn read_l2_per_block_gas_limit_returns_none_when_missing() {
    let s = MockStorage::default();
    assert_eq!(read_l2_per_block_gas_limit(&s.reader()).unwrap(), None);
}

#[test]
fn read_l2_base_fee_returns_none_when_missing() {
    let s = MockStorage::default();
    assert_eq!(read_l2_base_fee(&s.reader()).unwrap(), None);
}

// ======================================================================
// derive_next_block: the state-free half of block production
// ======================================================================

/// A parent carrying only the fields the derivation reads; the header-assembly
/// ones are pinned separately.
fn parent_block(number: u64, timestamp: u64, mix_hash: B256) -> ParentBlock {
    ParentBlock {
        hash: B256::ZERO,
        number,
        timestamp,
        mix_hash,
        gas_limit: 0,
        base_fee_per_gas: None,
    }
}

fn message_header(block_number: u64, timestamp: u64) -> L1IncomingMessageHeader {
    L1IncomingMessageHeader {
        kind: 3,
        poster: Address::ZERO,
        block_number,
        timestamp,
        request_id: None,
        l1_base_fee: None,
    }
}

#[test]
fn derives_the_next_block_fields() {
    let parent_mix = compute_arbos_mixhash(7, 1_000, 51, false);
    let parent = parent_block(42, 500, parent_mix);

    let derived = derive_next_block(parent, &message_header(1_010, 600));

    assert_eq!(derived.number, 43);
    assert_eq!(derived.timestamp, 600);
    assert_eq!(derived.time_passed, 100);
    assert_eq!(derived.l1_block_number, 1_010);
    assert_eq!(derived.arbos_version, 51);
    assert_eq!(derived.send_count, 7);
    assert_eq!(derived.mix_hash, compute_arbos_mixhash(7, 1_010, 51, false));
}

/// Block time never runs backwards: a message older than the parent is pinned
/// to the parent's timestamp, and `time_passed` is zero rather than negative.
#[test]
fn timestamp_never_precedes_the_parent() {
    let parent = parent_block(1, 900, compute_arbos_mixhash(0, 10, 51, false));

    let derived = derive_next_block(parent, &message_header(20, 800));

    assert_eq!(derived.timestamp, 900);
    assert_eq!(derived.time_passed, 0);
}

/// The L1 block number is monotonic: a sequencer-reported value below the parent's is clamped up to
/// it.
#[test]
fn l1_block_number_is_clamped_up_to_the_parent() {
    let parent = parent_block(1, 0, compute_arbos_mixhash(0, 10_538_022, 51, false));

    assert_eq!(
        derive_next_block(parent, &message_header(10_537_967, 0)).l1_block_number,
        10_538_022
    );
    assert_eq!(
        derive_next_block(parent, &message_header(10_538_099, 0)).l1_block_number,
        10_538_099
    );
}

/// Before ArbOS 8 the recorded L1 block number is the reported one plus one, and that offset feeds
/// the monotonic clamp and the mix_hash alike.
#[test]
fn pre_arbos8_reported_l1_block_is_incremented() {
    let parent = parent_block(1, 0, compute_arbos_mixhash(0, 0, 7, false));

    let derived = derive_next_block(parent, &message_header(100, 0));

    assert_eq!(derived.l1_block_number, 101);
    assert_eq!(derived.mix_hash, compute_arbos_mixhash(0, 101, 7, false));
}

// ======================================================================
// provisional_header: the pre-execution header the EVM env is built from
// ======================================================================

/// A parent with the fields header assembly inherits.
fn parent_for_header() -> ParentBlock {
    ParentBlock {
        hash: B256::repeat_byte(0xab),
        number: 42,
        timestamp: 500,
        mix_hash: compute_arbos_mixhash(7, 1_000, 51, false),
        gas_limit: 32_000_000,
        base_fee_per_gas: Some(123),
    }
}

#[test]
fn provisional_header_carries_the_parent_and_derived_fields() {
    let parent = parent_for_header();
    let message = message_header(1_010, 600);
    let derived = derive_next_block(parent, &message);

    let header = provisional_header(&parent, &derived, &message, 9, None);

    assert_eq!(header.parent_hash, parent.hash);
    assert_eq!(header.number, derived.number);
    assert_eq!(header.timestamp, derived.timestamp);
    assert_eq!(header.mix_hash, derived.mix_hash);
    assert_eq!(header.beneficiary, message.poster);
    assert_eq!(header.gas_limit, parent.gas_limit, "inherited unchanged");
    assert_eq!(
        header.nonce,
        B64::from(9u64.to_be_bytes()),
        "ArbOS keeps the delayed-message count in the nonce"
    );
}

/// The roots and gas are placeholders until the block has executed.
#[test]
fn provisional_header_leaves_post_execution_fields_empty() {
    let parent = parent_for_header();
    let message = message_header(1_010, 600);
    let derived = derive_next_block(parent, &message);

    let header = provisional_header(&parent, &derived, &message, 0, None);

    assert_eq!(header.state_root, B256::ZERO);
    assert_eq!(header.transactions_root, B256::ZERO);
    assert_eq!(header.receipts_root, B256::ZERO);
    assert_eq!(header.gas_used, 0);
}

/// ArbOS state wins; the parent's base fee is only the fallback.
#[test]
fn provisional_header_prefers_the_base_fee_in_state() {
    let parent = parent_for_header();
    let message = message_header(1_010, 600);
    let derived = derive_next_block(parent, &message);

    let from_state = provisional_header(&parent, &derived, &message, 0, Some(777));
    assert_eq!(from_state.base_fee_per_gas, Some(777));

    let fallback = provisional_header(&parent, &derived, &message, 0, None);
    assert_eq!(fallback.base_fee_per_gas, parent.base_fee_per_gas);
}

/// With neither a state value nor a parent one, the header carries no base fee
/// rather than defaulting to zero.
#[test]
fn provisional_header_leaves_the_base_fee_absent_when_neither_has_one() {
    let parent = ParentBlock {
        base_fee_per_gas: None,
        ..parent_for_header()
    };
    let message = message_header(1_010, 600);
    let derived = derive_next_block(parent, &message);

    let header = provisional_header(&parent, &derived, &message, 0, None);

    assert_eq!(header.base_fee_per_gas, None);
}

// ======================================================================
// finalize_header: layering execution's results onto the provisional one
// ======================================================================

fn outcome() -> ExecutionOutcome {
    ExecutionOutcome {
        state_root: B256::repeat_byte(0x11),
        transactions_root: B256::repeat_byte(0x22),
        receipts_root: B256::repeat_byte(0x33),
        logs_bloom: Bloom::repeat_byte(0x44),
        gas_used: 21_000,
    }
}

fn arb_info() -> ArbHeaderInfo {
    ArbHeaderInfo {
        send_root: B256::repeat_byte(0x55),
        send_count: 9,
        l1_block_number: 1_010,
        arbos_format_version: 51,
        collect_tips: true,
    }
}

fn provisional() -> Header {
    let parent = parent_for_header();
    let message = message_header(1_010, 600);
    let derived = derive_next_block(parent, &message);
    provisional_header(&parent, &derived, &message, 9, None)
}

#[test]
fn finalize_fills_in_what_execution_produced() {
    let header = finalize_header(provisional(), Some(&arb_info()), &[], &outcome());
    let o = outcome();

    assert_eq!(header.state_root, o.state_root);
    assert_eq!(header.transactions_root, o.transactions_root);
    assert_eq!(header.receipts_root, o.receipts_root);
    assert_eq!(header.logs_bloom, o.logs_bloom);
    assert_eq!(header.gas_used, o.gas_used);
}

#[test]
fn finalize_leaves_the_provisional_fields_alone() {
    let before = provisional();
    let after = finalize_header(before.clone(), Some(&arb_info()), &[], &outcome());

    assert_eq!(after.parent_hash, before.parent_hash);
    assert_eq!(after.beneficiary, before.beneficiary);
    assert_eq!(after.number, before.number);
    assert_eq!(after.timestamp, before.timestamp);
    assert_eq!(after.nonce, before.nonce);
    assert_eq!(after.gas_limit, before.gas_limit);
    assert_eq!(after.base_fee_per_gas, before.base_fee_per_gas);
    assert_eq!(after.difficulty, before.difficulty);
    assert_eq!(after.ommers_hash, before.ommers_hash);
}

#[test]
fn finalize_recomputes_the_mix_hash_from_arbos_state() {
    let info = arb_info();
    let header = finalize_header(provisional(), Some(&info), &[], &outcome());

    assert_eq!(header.mix_hash, info.compute_mix_hash());
    assert_ne!(
        header.mix_hash,
        provisional().mix_hash,
        "the provisional mix hash carried the parent's send count"
    );
}

#[test]
fn finalize_without_arbos_info_keeps_the_provisional_mix_hash() {
    let parent_extra = [0xaau8; 4];
    let header = finalize_header(provisional(), None, &parent_extra, &outcome());

    assert_eq!(header.mix_hash, provisional().mix_hash);
    assert_eq!(header.extra_data.len(), 32);
    assert_eq!(&header.extra_data[..4], &parent_extra);
    assert!(header.extra_data[4..].iter().all(|b| *b == 0));
}

#[test]
fn extra_data_is_the_send_root_when_arbos_state_has_one() {
    let info = arb_info();
    let header = finalize_header(provisional(), Some(&info), &[0xaa; 4], &outcome());

    assert_eq!(header.extra_data.len(), 32);
    assert_eq!(&header.extra_data[..], info.send_root.as_slice());
}

#[test]
fn send_root_comes_from_arbos_state_or_the_parent() {
    let info = arb_info();
    assert_eq!(block_send_root(Some(&info), &[0xbb; 32]), info.send_root);

    let parent_extra = [0xbbu8; 32];
    assert_eq!(
        block_send_root(None, &parent_extra),
        B256::from_slice(&parent_extra)
    );
}

#[test]
fn a_short_parent_extra_yields_no_send_root() {
    assert_eq!(block_send_root(None, &[0xbb; 4]), B256::ZERO);
}
