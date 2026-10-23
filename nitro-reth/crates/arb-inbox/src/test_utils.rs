// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use crate::{mux::BatchSegmentKind, sequencer_message::BROTLI_HEADER_BYTE};

pub fn brotli_compress(raw: &[u8]) -> Vec<u8> {
    nitro_brotli::compress(raw, 9, 22, nitro_brotli::Dictionary::Empty)
        .expect("brotli fixture compress")
}

/// Builds the fixed 40-byte batch header followed by `payload`.
pub fn frame(header: [u64; 5], payload: &[u8]) -> Vec<u8> {
    let mut data = Vec::with_capacity(40 + payload.len());
    for v in header {
        data.extend_from_slice(&v.to_be_bytes());
    }
    data.extend_from_slice(payload);
    data
}

/// RLP-encodes each segment as a byte string and concatenates them, the
/// on-wire form of a decompressed batch payload.
pub fn rlp_segments(segments: &[&[u8]]) -> Vec<u8> {
    let mut out = Vec::new();
    for seg in segments {
        out.extend_from_slice(&alloy_rlp::encode(*seg));
    }
    out
}

/// An `L2Message` segment: the kind byte followed by the message bytes.
pub fn l2_segment(msg: &[u8]) -> Vec<u8> {
    let mut seg = vec![BatchSegmentKind::L2Message as u8];
    seg.extend_from_slice(msg);
    seg
}

/// A batch of `segments` leaving `after_delayed_messages` behind, with bounds
/// wide enough that no block number or timestamp can put it out of range.
pub fn batch(segments: &[&[u8]], after_delayed_messages: u64) -> Vec<u8> {
    let mut payload = vec![BROTLI_HEADER_BYTE];
    payload.extend_from_slice(&brotli_compress(&rlp_segments(segments)));
    frame([0, u64::MAX, 0, u64::MAX, after_delayed_messages], &payload)
}

/// A one-segment batch carrying `msg`, the way a signed transaction reaches the chain.
pub fn l2_message_batch(msg: &[u8]) -> Vec<u8> {
    batch(&[&l2_segment(msg)], 0)
}

/// A batch that reads delayed messages rather than carrying an L2 message, the way a deposit or a
/// retryable reaches the chain.
pub fn delayed_message_batch(after_delayed_messages: u64) -> Vec<u8> {
    batch(
        &[&[BatchSegmentKind::DelayedMessages as u8]],
        after_delayed_messages,
    )
}
