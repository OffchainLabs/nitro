// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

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
        let elements = blob.chunks_exact(FIELD_ELEMENT_BYTES_USIZE);
        for element in elements.clone() {
            stream.extend_from_slice(&element[1..]);
        }
        let mut acc = 0u32;
        let mut bits = 0;
        for element in elements {
            acc |= u32::from(element[0]) << bits;
            bits += SPARE_BITS;
            if bits >= 8 {
                stream.push(acc.to_le_bytes()[0]);
                acc >>= 8;
                bits -= 8;
            }
        }
    }
    let mut rest = stream.as_slice();
    Ok(Header::decode_bytes(&mut rest, false)?.to_vec())
}

/// Spreads `data` over as many blobs as it takes; port of Go's `blobs.EncodeBlobs`.
#[cfg(any(test, feature = "test-utils"))]
pub fn encode_blobs(data: &[u8]) -> Vec<Vec<u8>> {
    use alloy_eips::eip4844::BYTES_PER_BLOB;

    const BODY: usize = FIELD_ELEMENT_BYTES_USIZE - 1;
    const SPARE_MASK: u32 = (1 << SPARE_BITS) - 1;
    let stream = alloy_rlp::encode(data);
    let mut blobs = Vec::new();
    for chunk in stream.chunks(USABLE_BYTES_PER_BLOB) {
        let mut blob = vec![0u8; BYTES_PER_BLOB];
        let (bodies, packed) = chunk.split_at(chunk.len().min(BYTES_PER_BLOB / 32 * BODY));
        for (element, body) in blob
            .chunks_exact_mut(FIELD_ELEMENT_BYTES_USIZE)
            .zip(bodies.chunks(BODY))
        {
            element[1..=body.len()].copy_from_slice(body);
        }
        let mut acc = 0u32;
        let mut bits = 0;
        let mut element = 0;
        for &byte in packed {
            acc |= u32::from(byte) << bits;
            bits += 8;
            while bits >= SPARE_BITS {
                blob[element * FIELD_ELEMENT_BYTES_USIZE] = (acc & SPARE_MASK).to_le_bytes()[0];
                acc >>= SPARE_BITS;
                bits -= SPARE_BITS;
                element += 1;
            }
        }
        if bits > 0 {
            blob[element * FIELD_ELEMENT_BYTES_USIZE] = (acc & SPARE_MASK).to_le_bytes()[0];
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

    /// A blob whose RLP stream starts with `stream`.
    fn blob_with_stream(stream: &[u8]) -> Vec<u8> {
        let mut blob = vec![0u8; BYTES_PER_BLOB];
        for (element, body) in blob.chunks_exact_mut(32).zip(stream.chunks(31)) {
            element[1..=body.len()].copy_from_slice(body);
        }
        blob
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

    #[test]
    fn one_blob_holds_exactly_130044_payload_bytes() {
        assert_eq!(encode_blobs(&vec![1u8; 130_044]).len(), 1);
        assert_eq!(encode_blobs(&vec![1u8; 130_045]).len(), 2);
    }

    #[test]
    fn zero_blobs_is_an_error() {
        assert!(decode_blobs(&[]).is_err());
    }

    #[test]
    fn all_zero_blob_decodes_to_one_zero_byte() {
        assert_eq!(decode_blobs(&[blob_with_stream(&[])]).expect("decode"), [0]);
    }

    #[test]
    fn malformed_rlp_is_an_error() {
        let list_header = [0xc0];
        let non_canonical_single_byte = [0x81, 0x05];
        let non_canonical_size = [0xb8, 0x05, 1, 2, 3, 4, 5];
        let length_past_the_end = [0xba, 0xff, 0xff, 0xff];
        for stream in [
            &list_header[..],
            &non_canonical_single_byte,
            &non_canonical_size,
            &length_past_the_end,
        ] {
            assert!(
                decode_blobs(&[blob_with_stream(stream)]).is_err(),
                "{stream:02x?}"
            );
        }
    }

    #[test]
    fn bytes_after_the_string_are_ignored() {
        let decoded = decode_blobs(&[blob_with_stream(&[0x82, 0xaa, 0xbb, 0xff])]).expect("decode");
        assert_eq!(decoded, [0xaa, 0xbb]);
    }
}
