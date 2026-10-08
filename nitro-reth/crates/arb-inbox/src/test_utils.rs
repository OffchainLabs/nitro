// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

pub(crate) fn brotli_compress(raw: &[u8]) -> Vec<u8> {
    nitro_brotli::compress(raw, 9, 22, nitro_brotli::Dictionary::Empty)
        .expect("brotli fixture compress")
}

/// Builds the fixed 40-byte batch header followed by `payload`.
pub(crate) fn frame(header: [u64; 5], payload: &[u8]) -> Vec<u8> {
    let mut data = Vec::with_capacity(40 + payload.len());
    for v in header {
        data.extend_from_slice(&v.to_be_bytes());
    }
    data.extend_from_slice(payload);
    data
}

/// RLP-encodes each segment as a byte string and concatenates them, the
/// on-wire form of a decompressed batch payload.
pub(crate) fn rlp_segments(segments: &[&[u8]]) -> Vec<u8> {
    let mut out = Vec::new();
    for seg in segments {
        out.extend_from_slice(&alloy_rlp::encode(*seg));
    }
    out
}
