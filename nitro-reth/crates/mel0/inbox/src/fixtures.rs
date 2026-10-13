// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Messages to fill an `InboxFixture` with.

use alloy_primitives::{Address, B256, U256, keccak256};
use arbos_types::{
    L1_MESSAGE_TYPE_BATCH_POSTING_REPORT, L1_MESSAGE_TYPE_L2_MESSAGE, L1IncomingMessage,
    L1IncomingMessageHeader,
};

/// Delayed message `seq_num`, every field distinct per message.
pub fn delayed_message(seq_num: u64) -> L1IncomingMessage {
    L1IncomingMessage {
        header: L1IncomingMessageHeader {
            kind: L1_MESSAGE_TYPE_L2_MESSAGE,
            poster: Address::repeat_byte(0x11),
            block_number: 0x2222 + seq_num,
            timestamp: 0x3333 + seq_num,
            request_id: Some(B256::from(U256::from(seq_num))),
            l1_base_fee: Some(U256::from(0x4444 + seq_num)),
        },
        l2_msg: vec![seq_num as u8, 0xde, 0xad].into(),
        legacy_batch_gas_cost: None,
        batch_data_stats: None,
    }
}

/// Delayed message `seq_num`, reporting batch `batch_number` posted as `batch`.
pub fn batch_posting_report(seq_num: u64, batch: &[u8], batch_number: u64) -> L1IncomingMessage {
    let mut l2_msg = U256::from(0x5555).to_be_bytes::<32>().to_vec();
    l2_msg.extend_from_slice(Address::repeat_byte(0x66).as_slice());
    l2_msg.extend_from_slice(keccak256(batch).as_slice());
    l2_msg.extend_from_slice(&U256::from(batch_number).to_be_bytes::<32>());
    l2_msg.extend_from_slice(&U256::from(0x7777).to_be_bytes::<32>());
    let mut report = delayed_message(seq_num);
    report.header.kind = L1_MESSAGE_TYPE_BATCH_POSTING_REPORT;
    report.l2_msg = l2_msg.into();
    report
}

/// Batch `index`: a 40-byte header ending in `afterDelayedMessagesRead`, then a payload.
pub fn batch(index: u64, after_delayed: u64) -> Vec<u8> {
    let mut data: Vec<u8> = [100, 200, 300, 400]
        .map(|bound| bound + index)
        .into_iter()
        .chain([after_delayed])
        .flat_map(u64::to_be_bytes)
        .collect();
    data.extend([index as u8, 0xab, 0xcd]);
    data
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
