// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Where a walk gets its preimages from.
//!
//! Mirrors Go's `PreimageResolver` / `wavmio.ResolveTypedPreimage`. Natively
//! it is the recorded [`Preimages`] map; in the machine, the `ReadPreImage`
//! host-io — hence a trait, not the map.

use std::collections::HashMap;

use alloy_primitives::B256;
use arb_da_provider::{PreimageType, Preimages};

/// Serves preimages by hash, per hashing scheme.
pub trait PreimageResolver {
    /// Returns the bytes whose `ty`-hash is `hash`.
    fn resolve_typed_preimage(
        &self,
        ty: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError>;
}

/// A resolver could not produce the bytes asked for.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum PreimageError {
    /// Nothing is recorded under that hash.
    #[error("no {ty:?} preimage recorded for {hash}")]
    NotFound { ty: PreimageType, hash: B256 },

    /// The resolver serves a different hashing scheme, so nothing was looked up.
    #[error("resolver serves {want:?} preimages only, not {ty:?}")]
    UnsupportedType {
        ty: PreimageType,
        want: PreimageType,
    },
}

impl PreimageResolver for Preimages {
    fn resolve_typed_preimage(
        &self,
        ty: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        self.get(&ty)
            .and_then(|bucket| bucket.get(&hash))
            .cloned()
            .ok_or(PreimageError::NotFound { ty, hash })
    }
}

/// A plain keccak bucket, which is all a storage walk needs. It cannot answer
/// for any other hashing scheme.
impl PreimageResolver for HashMap<B256, Vec<u8>> {
    fn resolve_typed_preimage(
        &self,
        ty: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        if ty != PreimageType::Keccak256 {
            return Err(PreimageError::UnsupportedType {
                ty,
                want: PreimageType::Keccak256,
            });
        }
        self.get(&hash)
            .cloned()
            .ok_or(PreimageError::NotFound { ty, hash })
    }
}

impl<R: PreimageResolver> PreimageResolver for &R {
    fn resolve_typed_preimage(
        &self,
        ty: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        (**self).resolve_typed_preimage(ty, hash)
    }
}

#[cfg(test)]
mod tests {
    use arb_da_provider::record_preimage;

    use super::*;
    use crate::{TrieWalkError, read_trie_value};

    const HASH: B256 = B256::repeat_byte(0x11);

    #[test]
    fn preimages_resolve_the_bytes_filed_under_a_type_and_hash() {
        let mut preimages = Preimages::new();
        record_preimage(&mut preimages, PreimageType::Keccak256, HASH, vec![1, 2, 3]);

        assert_eq!(
            preimages.resolve_typed_preimage(PreimageType::Keccak256, HASH),
            Ok(vec![1, 2, 3])
        );
    }

    #[test]
    fn preimages_do_not_answer_from_another_types_bucket() {
        let mut preimages = Preimages::new();
        record_preimage(&mut preimages, PreimageType::Sha2_256, HASH, vec![9]);

        assert_eq!(
            preimages.resolve_typed_preimage(PreimageType::Keccak256, HASH),
            Err(PreimageError::NotFound {
                ty: PreimageType::Keccak256,
                hash: HASH
            })
        );
        assert_eq!(
            preimages.resolve_typed_preimage(PreimageType::Sha2_256, HASH),
            Ok(vec![9])
        );
    }

    #[test]
    fn an_unrecorded_hash_is_not_found() {
        assert_eq!(
            Preimages::new().resolve_typed_preimage(PreimageType::Keccak256, HASH),
            Err(PreimageError::NotFound {
                ty: PreimageType::Keccak256,
                hash: HASH
            })
        );
    }

    /// Another scheme is unsupported, not unrecorded: no lookup happened.
    #[test]
    fn a_flat_map_serves_keccak_preimages_only() {
        let bucket = HashMap::from([(HASH, vec![7u8])]);

        assert_eq!(
            bucket.resolve_typed_preimage(PreimageType::Keccak256, HASH),
            Ok(vec![7])
        );
        for ty in [
            PreimageType::Sha2_256,
            PreimageType::EthVersionedHash,
            PreimageType::DaCertificate,
        ] {
            assert_eq!(
                bucket.resolve_typed_preimage(ty, HASH),
                Err(PreimageError::UnsupportedType {
                    ty,
                    want: PreimageType::Keccak256
                })
            );
        }

        // The wording has to separate the two cases, or the caller is misled.
        assert_eq!(
            bucket
                .resolve_typed_preimage(PreimageType::Sha2_256, HASH)
                .unwrap_err()
                .to_string(),
            "resolver serves Keccak256 preimages only, not Sha2_256"
        );
        assert_eq!(
            bucket
                .resolve_typed_preimage(PreimageType::Keccak256, B256::repeat_byte(0x22))
                .unwrap_err()
                .to_string(),
            format!(
                "no Keccak256 preimage recorded for {}",
                B256::repeat_byte(0x22)
            )
        );
    }

    /// Recorder and reader fail the same way whichever resolver is behind them.
    #[test]
    fn resolve_over_a_preimage_map_reports_a_missing_node_the_same_way() {
        let root = B256::repeat_byte(0xaa);
        assert_eq!(
            read_trie_value(&Preimages::new(), root, HASH),
            Err(TrieWalkError::MissingNode { hash: root })
        );
    }
}
