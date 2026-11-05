// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Batches posted as EIP-4844 blobs: the sequencer message carries only the
//! blobs' versioned hashes, and the payload is spread over the blobs
//! themselves.

mod codec;

use std::error::Error;

use alloy_eips::eip4844::BYTES_PER_BLOB;
use alloy_primitives::B256;
use arb_inbox::{DaError, DaReader};
#[cfg(any(test, feature = "test-utils"))]
pub use codec::encode_blobs;
use tracing::error;

/// Where the versioned hashes start: after the 40-byte batch header and the header byte.
const HASHES_OFFSET: usize = 41;

/// What a blob lookup reports when it cannot serve a blob.
pub type BlobLookupError = Box<dyn Error + Send + Sync + 'static>;

/// Recovers a blob-posted batch by looking up each versioned hash through `resolve_blob`.
pub struct BlobDaReader<F> {
    resolve_blob: F,
}

impl<F> BlobDaReader<F> {
    pub fn new(resolve_blob: F) -> Self {
        Self { resolve_blob }
    }
}

impl<F> DaReader for BlobDaReader<F>
where
    F: Fn(B256) -> Result<Vec<u8>, BlobLookupError>,
{
    fn recover_payload(
        &self,
        batch_num: u64,
        batch_block_hash: B256,
        sequencer_msg: &[u8],
    ) -> Result<Vec<u8>, DaError> {
        let hashes = versioned_hashes(sequencer_msg)?;
        let mut blobs = Vec::with_capacity(hashes.len());
        for &hash in &hashes {
            let blob = (self.resolve_blob)(hash).map_err(DaError::Provider)?;
            if blob.len() != BYTES_PER_BLOB {
                return Err(DaError::Provider(
                    format!(
                        "blob {hash} has {} bytes, expected {BYTES_PER_BLOB}", blob.len()
                    ).into(),
                ));
            }
            blobs.push(blob);
        }
        match codec::decode_blobs(&blobs) {
            Ok(payload) => Ok(payload),
            // The KZG commitment proves the blobs were posted, not that they hold a valid batch.
            // Undecodable blobs yield empty batch.
            Err(err) => {
                error!(
                    batch_num,
                    %batch_block_hash,
                    ?hashes,
                    %err,
                    "failed to decode blobs, treating the batch as empty"
                );
                Ok(Vec::new())
            }
        }
    }
}

fn versioned_hashes(sequencer_msg: &[u8]) -> Result<Vec<B256>, DaError> {
    let Some(hashes) = sequencer_msg.get(HASHES_OFFSET..) else {
        return Err(DaError::MalformedSequencerMessage(format!(
            "expected at least {HASHES_OFFSET} bytes, got {}",
            sequencer_msg.len()
        )));
    };
    if hashes.len() % B256::len_bytes() != 0 {
        return Err(DaError::MalformedSequencerMessage(format!(
            "{} bytes of blob hashes is not a whole number of hashes",
            hashes.len()
        )));
    }
    Ok(hashes
        .chunks_exact(B256::len_bytes())
        .map(B256::from_slice)
        .collect())
}

#[cfg(test)]
mod tests {
    use std::{cell::RefCell, collections::HashMap};

    use alloy_eips::eip4844::VERSIONED_HASH_VERSION_KZG;
    use alloy_primitives::keccak256;
    use arb_inbox::{
        BLOB_HASHES_BYTE, DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE, DaReaderRegistry, SequencerMessage,
        test_utils::{l2_message_batch, l2_segment},
    };

    use super::*;

    const BATCH_NUM: u64 = 7;
    const BLOCK_HASH: B256 = B256::ZERO;

    fn sequencer_msg(hashes: &[B256]) -> Vec<u8> {
        let mut msg = vec![0u8; HASHES_OFFSET - 1];
        msg.push(BLOB_HASHES_BYTE);
        for hash in hashes {
            msg.extend_from_slice(hash.as_slice());
        }
        msg
    }

    fn file(blobs: Vec<Vec<u8>>) -> (Vec<B256>, HashMap<B256, Vec<u8>>) {
        let mut hashes = Vec::new();
        let mut store = HashMap::new();
        for blob in blobs {
            let mut hash = keccak256(&blob);
            hash[0] = VERSIONED_HASH_VERSION_KZG;
            hashes.push(hash);
            store.insert(hash, blob);
        }
        (hashes, store)
    }

    fn reader_over(
        store: HashMap<B256, Vec<u8>>,
    ) -> BlobDaReader<impl Fn(B256) -> Result<Vec<u8>, BlobLookupError>> {
        BlobDaReader::new(move |hash| {
            store
                .get(&hash)
                .cloned()
                .ok_or_else(|| format!("no blob {hash}").into())
        })
    }

    fn parse(msg: &[u8], store: HashMap<B256, Vec<u8>>) -> SequencerMessage {
        let mut readers = DaReaderRegistry::new();
        readers
            .register(BLOB_HASHES_BYTE, reader_over(store))
            .expect("fresh registry");
        SequencerMessage::parse(
            msg,
            BATCH_NUM,
            BLOCK_HASH,
            DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE,
            &readers,
        )
        .expect("parse")
    }

    fn brotli_payload(l2: &[u8]) -> Vec<u8> {
        l2_message_batch(l2)[HASHES_OFFSET - 1..].to_vec()
    }

    #[test]
    fn recovers_payload_spread_over_blobs() {
        let payload = brotli_payload(b"hello l2");
        let (hashes, store) = file(encode_blobs(&payload));

        let recovered = reader_over(store)
            .recover_payload(BATCH_NUM, BLOCK_HASH, &sequencer_msg(&hashes))
            .expect("recover");

        assert_eq!(recovered, payload);
    }

    #[test]
    fn recovers_payload_spanning_three_blobs() {
        let payload: Vec<u8> = (0..300_000u32).map(|i| (i % 251) as u8).collect();
        let (hashes, store) = file(encode_blobs(&payload));
        assert_eq!(hashes.len(), 3);

        let recovered = reader_over(store)
            .recover_payload(BATCH_NUM, BLOCK_HASH, &sequencer_msg(&hashes))
            .expect("recover");

        assert_eq!(recovered, payload);
    }

    #[test]
    fn parser_decodes_segments_out_of_a_blob_batch() {
        let (hashes, store) = file(encode_blobs(&brotli_payload(b"hello l2")));
        let parsed = parse(&sequencer_msg(&hashes), store);
        assert_eq!(parsed.segments, vec![l2_segment(b"hello l2")]);
    }

    #[test]
    fn message_shorter_than_the_hashes_offset_is_malformed() {
        let msg = sequencer_msg(&[]);
        let err = reader_over(HashMap::new())
            .recover_payload(BATCH_NUM, BLOCK_HASH, &msg[..HASHES_OFFSET - 1])
            .unwrap_err();
        assert!(
            matches!(err, DaError::MalformedSequencerMessage(_)),
            "{err}"
        );
    }

    #[test]
    fn partial_hash_is_malformed() {
        let mut msg = sequencer_msg(&[B256::repeat_byte(0xaa)]);
        msg.pop();
        let err = reader_over(HashMap::new())
            .recover_payload(BATCH_NUM, BLOCK_HASH, &msg)
            .unwrap_err();
        assert!(
            matches!(err, DaError::MalformedSequencerMessage(_)),
            "{err}"
        );
    }

    #[test]
    fn no_hashes_is_an_empty_batch() {
        let recovered = reader_over(HashMap::new())
            .recover_payload(BATCH_NUM, BLOCK_HASH, &sequencer_msg(&[]))
            .expect("recover");
        assert!(recovered.is_empty());
    }

    #[test]
    fn lookup_failure_is_a_provider_error_with_the_cause_kept() {
        let hash = B256::repeat_byte(0xaa);
        let err = reader_over(HashMap::new())
            .recover_payload(BATCH_NUM, BLOCK_HASH, &sequencer_msg(&[hash]))
            .unwrap_err();
        assert!(matches!(err, DaError::Provider(_)), "{err}");
        assert!(
            err.to_string().contains(&format!("no blob {hash}")),
            "{err}"
        );
    }

    #[test]
    fn blob_of_the_wrong_length_is_a_provider_error() {
        for actual in [5, BYTES_PER_BLOB - 1, BYTES_PER_BLOB + 1] {
            let hash = B256::repeat_byte(0xaa);
            let store = HashMap::from([(hash, vec![0u8; actual])]);
            let err = reader_over(store)
                .recover_payload(BATCH_NUM, BLOCK_HASH, &sequencer_msg(&[hash]))
                .unwrap_err();
            assert!(matches!(err, DaError::Provider(_)), "{err}");
            assert!(
                err.to_string()
                    .contains(&format!("{hash} has {actual} bytes")),
                "{err}"
            );
        }
    }

    #[test]
    fn hashes_resolve_in_message_order_with_duplicates() {
        let (hashes, store) = file(encode_blobs(&vec![1u8; 200_000]));
        let [first, second] = hashes[..] else {
            panic!("two blobs");
        };
        let requested = RefCell::new(Vec::new());
        let reader = BlobDaReader::new(|hash| {
            requested.borrow_mut().push(hash);
            Ok(store[&hash].clone())
        });

        reader
            .recover_payload(
                BATCH_NUM,
                BLOCK_HASH,
                &sequencer_msg(&[second, first, second]),
            )
            .expect("recover");

        assert_eq!(requested.into_inner(), [second, first, second]);
    }

    /// A blob that passes every structural check but holds no RLP string is
    /// an empty batch, as it is for Go nodes.
    #[test]
    fn undecodable_blob_is_an_empty_batch() {
        let (hashes, store) = file(vec![vec![0xffu8; BYTES_PER_BLOB]]);
        let parsed = parse(&sequencer_msg(&hashes), store);
        assert!(parsed.segments.is_empty());
    }
}
