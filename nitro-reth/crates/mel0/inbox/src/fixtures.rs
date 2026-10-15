// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Messages to fill an `InboxFixture` with.

use alloy_primitives::{Address, U256, keccak256};
use arbos_types::{
    L1_MESSAGE_TYPE_BATCH_POSTING_REPORT, L1IncomingMessage, parse_incoming_l1_message,
};
use mel0_chain_storage::test_utils::delayed_message_at;

/// Delayed message `seq_num`, reporting batch `batch_number` posted as `batch`.
pub fn batch_posting_report(seq_num: u64, batch: &[u8], batch_number: u64) -> L1IncomingMessage {
    let mut l2_msg = U256::from(0x5555).to_be_bytes::<32>().to_vec();
    l2_msg.extend_from_slice(Address::repeat_byte(0x66).as_slice());
    l2_msg.extend_from_slice(keccak256(batch).as_slice());
    l2_msg.extend_from_slice(&U256::from(batch_number).to_be_bytes::<32>());
    l2_msg.extend_from_slice(&U256::from(0x7777).to_be_bytes::<32>());
    let mut report = parse_incoming_l1_message(&delayed_message_at(seq_num)).expect("parses");
    report.header.kind = L1_MESSAGE_TYPE_BATCH_POSTING_REPORT;
    report.l2_msg = l2_msg.into();
    report
}

/// A batch the multiplexer parses: open bounds, then one brotli-compressed L2 segment.
pub fn l2_batch(l2: &[u8], after_delayed: u64) -> Vec<u8> {
    // BatchSegmentKindL2Message, then the message, as one RLP string.
    let segment = [&[0u8][..], l2].concat();
    assert!(segment.len() <= 55, "a short RLP string");
    let raw = [&[0x80 + segment.len() as u8][..], &segment].concat();
    let compressed =
        nitro_brotli::compress(&raw, 9, 22, nitro_brotli::Dictionary::Empty).expect("compress");
    let mut data: Vec<u8> = [0, u64::MAX, 0, u64::MAX, after_delayed]
        .into_iter()
        .flat_map(u64::to_be_bytes)
        .collect();
    data.push(0); // the brotli header byte
    data.extend_from_slice(&compressed);
    data
}
