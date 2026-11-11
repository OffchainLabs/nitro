// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! How Go's `util/blobs` spreads a payload over blobs: the payload is
//! RLP-encoded as one byte string, then each field element takes 31 bytes of
//! that stream in its low bytes and 6 bits in its top byte, so every field
//! element stays below the BLS modulus.

use alloy_eips::eip4844::{
    FIELD_ELEMENT_BYTES_USIZE, USABLE_BITS_PER_FIELD_ELEMENT, USABLE_BYTES_PER_BLOB,
};
use alloy_rlp::Header;

/// Bits of a field element's top byte that stay below the BLS modulus.
const SPARE_BITS: usize = USABLE_BITS_PER_FIELD_ELEMENT - 8 * (FIELD_ELEMENT_BYTES_USIZE - 1);

/// The payload the blobs carry; port of Go's `blobs.DecodeBlobs`. Each blob must be whole.
pub(crate) fn decode_blobs(blobs: &[Vec<u8>]) -> Result<Vec<u8>, alloy_rlp::Error> {
    let mut stream = Vec::with_capacity(blobs.len() * USABLE_BYTES_PER_BLOB);
    for blob in blobs {
        for element in blob.as_chunks::<FIELD_ELEMENT_BYTES_USIZE>().0 {
            stream.extend_from_slice(&element[1..]);
        }
        let mut accumulator = 0u32;
        let mut bits = 0;
        for &top_byte in blob.iter().step_by(FIELD_ELEMENT_BYTES_USIZE) {
            accumulator |= u32::from(top_byte) << bits;
            bits += SPARE_BITS;
            if bits >= 8 {
                stream.push(accumulator.to_le_bytes()[0]);
                accumulator >>= 8;
                bits -= 8;
            }
        }
    }
    Header::decode_bytes(&mut stream.as_slice(), false).map(<[u8]>::to_vec)
}

/// Spreads `data` over as many blobs as it takes; port of Go's `blobs.EncodeBlobs`.
#[cfg(any(test, feature = "test-utils"))]
pub fn encode_blobs(data: &[u8]) -> Vec<Vec<u8>> {
    use alloy_eips::eip4844::BYTES_PER_BLOB;

    const BODY_BYTES: usize = FIELD_ELEMENT_BYTES_USIZE - 1;
    const ALL_BODIES_BYTES: usize = BYTES_PER_BLOB / FIELD_ELEMENT_BYTES_USIZE * BODY_BYTES;
    const SPARE_MASK: u32 = (1 << SPARE_BITS) - 1;
    let stream = alloy_rlp::encode(data);
    let mut blobs = Vec::new();
    for chunk in stream.chunks(USABLE_BYTES_PER_BLOB) {
        let mut blob = vec![0u8; BYTES_PER_BLOB];
        let (bodies, packed) = chunk.split_at(chunk.len().min(ALL_BODIES_BYTES));
        for (element, body) in blob
            .as_chunks_mut::<FIELD_ELEMENT_BYTES_USIZE>()
            .0
            .iter_mut()
            .zip(bodies.chunks(BODY_BYTES))
        {
            element[1..=body.len()].copy_from_slice(body);
        }
        let mut top_bytes = blob.iter_mut().step_by(FIELD_ELEMENT_BYTES_USIZE);
        let mut accumulator = 0u32;
        let mut bits = 0;
        for &byte in packed {
            accumulator |= u32::from(byte) << bits;
            bits += 8;
            while bits >= SPARE_BITS {
                *top_bytes.next().expect("a chunk's spare bits fit its blob") =
                    (accumulator & SPARE_MASK).to_le_bytes()[0];
                accumulator >>= SPARE_BITS;
                bits -= SPARE_BITS;
            }
        }
        if bits > 0 {
            *top_bytes.next().expect("a chunk's spare bits fit its blob") =
                accumulator.to_le_bytes()[0];
        }
        blobs.push(blob);
    }
    blobs
}

#[cfg(test)]
mod tests {
    use alloy_eips::eip4844::BYTES_PER_BLOB;
    use alloy_primitives::{hex, keccak256};
    use serde::Deserialize;

    use super::*;

    /// What Go's `blobs.EncodeBlobs` produced for each input, as one keccak
    /// per blob, so a shared encoding mistake cannot hide behind a Rust-only
    /// round trip. `testdata/blob_vectors.json` was generated once by a
    /// throwaway Go program at nitro commit 918ecb5e1; regenerate it the same
    /// way if the inputs change.
    #[derive(Deserialize)]
    struct Vector {
        name: String,
        input_hex: Option<String>,
        generated: Option<Generated>,
        blob_keccaks: Vec<String>,
    }

    #[derive(Deserialize)]
    struct Generated {
        seed: u64,
        len: usize,
    }

    impl Vector {
        fn input(&self) -> Vec<u8> {
            match (&self.input_hex, &self.generated) {
                (Some(hex), None) => hex::decode(hex).expect("vector hex"),
                (None, Some(generated)) => generate(generated.seed, generated.len),
                _ => panic!("vector {} must give input_hex or generated", self.name),
            }
        }
    }

    /// Byte i of a generated input is the top byte of a 64-bit LCG state after
    /// i+1 steps; the Go generator used the same recurrence.
    fn generate(seed: u64, len: usize) -> Vec<u8> {
        let mut state = seed;
        (0..len)
            .map(|_| {
                state = state
                    .wrapping_mul(6_364_136_223_846_793_005)
                    .wrapping_add(1_442_695_040_888_963_407);
                (state >> 56).to_le_bytes()[0]
            })
            .collect()
    }

    fn vectors() -> Vec<Vector> {
        serde_json::from_str(include_str!("../../testdata/blob_vectors.json")).expect("vectors")
    }

    #[test]
    fn encoder_matches_go_blob_for_blob() {
        for vector in vectors() {
            let keccaks: Vec<String> = encode_blobs(&vector.input())
                .iter()
                .map(|blob| hex::encode(keccak256(blob)))
                .collect();
            assert_eq!(keccaks, vector.blob_keccaks, "{}", vector.name);
        }
    }

    #[test]
    fn decoder_inverts_encoder() {
        for vector in vectors() {
            let input = vector.input();
            let decoded = decode_blobs(&encode_blobs(&input)).expect("decode");
            assert_eq!(decoded, input, "{}", vector.name);
        }
    }

    /// Go's RLP decoder is strict about canonical encodings; a lenient port
    /// would accept a batch Go nodes treated as empty.
    #[test]
    fn malformed_rlp_is_an_error() {
        let list_header = [0xc0];
        let non_canonical_single_byte = [0x81, 0x05];
        let non_canonical_size = [0xb8, 0x05, 1, 2, 3, 4, 5];
        let length_past_the_end = [0xba, 0xff, 0xff, 0xff];
        let leading_zero_size = [0xb9, 0x00, 0x40];
        for stream in [
            &list_header[..],
            &non_canonical_single_byte,
            &non_canonical_size,
            &length_past_the_end,
            &leading_zero_size,
        ] {
            let mut blob = vec![0u8; BYTES_PER_BLOB];
            blob[1..=stream.len()].copy_from_slice(stream);
            assert!(decode_blobs(&[blob]).is_err(), "{stream:02x?}");
        }
    }
}
