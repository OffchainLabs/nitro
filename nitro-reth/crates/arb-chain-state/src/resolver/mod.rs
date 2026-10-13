// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Where a walk gets its preimages from.
//!
//! Mirrors Go's `PreimageResolver` / `wavmio.ResolveTypedPreimage`: the
//! recorded [`Preimages`] map natively, the `ReadPreImage` host-io in the
//! machine — hence a trait.

mod cache;
mod oracle;

use std::collections::HashMap;

use alloy_primitives::B256;
use arb_da_provider::{PreimageType, Preimages};
pub use cache::CachingResolver;
pub use oracle::OracleResolver;

/// Serves preimages by hash, per hashing scheme.
pub trait PreimageResolver {
    fn resolve_typed_preimage(
        &self,
        preimage_type: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError>;
}

/// A resolver could not produce the bytes asked for.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum PreimageError {
    /// Nothing is recorded under that hash.
    #[error("no {preimage_type:?} preimage recorded for {hash}")]
    NotFound {
        preimage_type: PreimageType,
        hash: B256,
    },

    /// The resolver serves a different hashing scheme, so nothing was looked up.
    #[error("resolver serves {want:?} preimages only, not {preimage_type:?}")]
    UnsupportedType {
        preimage_type: PreimageType,
        want: PreimageType,
    },
}

/// A `&R` or `&mut R` resolves as `R` does, so a resolver can be lent to a walk.
impl<R: PreimageResolver + ?Sized> PreimageResolver for &R {
    fn resolve_typed_preimage(
        &self,
        preimage_type: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        (**self).resolve_typed_preimage(preimage_type, hash)
    }
}

impl<R: PreimageResolver + ?Sized> PreimageResolver for &mut R {
    fn resolve_typed_preimage(
        &self,
        preimage_type: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        (**self).resolve_typed_preimage(preimage_type, hash)
    }
}

impl PreimageResolver for Preimages {
    fn resolve_typed_preimage(
        &self,
        preimage_type: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        self.get(&preimage_type)
            .and_then(|bucket| bucket.get(&hash))
            .cloned()
            .ok_or(PreimageError::NotFound {
                preimage_type,
                hash,
            })
    }
}

/// A plain keccak bucket, all a storage walk needs; no other scheme.
impl PreimageResolver for HashMap<B256, Vec<u8>> {
    fn resolve_typed_preimage(
        &self,
        preimage_type: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        if preimage_type != PreimageType::Keccak256 {
            return Err(PreimageError::UnsupportedType {
                preimage_type,
                want: PreimageType::Keccak256,
            });
        }
        self.get(&hash).cloned().ok_or(PreimageError::NotFound {
            preimage_type,
            hash,
        })
    }
}

#[cfg(test)]
mod tests {
    use arb_da_provider::record_preimage;

    use super::*;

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
                preimage_type: PreimageType::Keccak256,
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
                preimage_type: PreimageType::Keccak256,
                hash: HASH
            })
        );
    }

    #[test]
    fn a_flat_map_serves_keccak_preimages_only() {
        let bucket = HashMap::from([(HASH, vec![7u8])]);

        assert_eq!(
            bucket.resolve_typed_preimage(PreimageType::Keccak256, HASH),
            Ok(vec![7])
        );
        for preimage_type in [
            PreimageType::Sha2_256,
            PreimageType::EthVersionedHash,
            PreimageType::DACertificate,
        ] {
            assert_eq!(
                bucket.resolve_typed_preimage(preimage_type, HASH),
                Err(PreimageError::UnsupportedType {
                    preimage_type,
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
}
