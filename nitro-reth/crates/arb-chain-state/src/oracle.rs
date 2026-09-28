// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Letting the database read through the `wavmio` host.
//!
//! The host oracle cannot fail — a preimage it does not have traps the
//! machine — and it mutates, since it is a handle on host state. The
//! resolver trait the trie walk is written against is fallible and shared.
//! This adapter bridges the two, so `BlockStateDb<OracleResolver<HostOracle>>`
//! is the wasm build and `BlockStateDb<Preimages>` the native tests, over the
//! same walk.

use std::cell::RefCell;

use alloy_primitives::B256;
use arb_wavmio::WavmioOracle;
use mel0_chain_storage::{PreimageError, PreimageResolver, PreimageType};

/// A `WavmioOracle` seen as a `PreimageResolver`.
#[derive(Debug)]
pub struct OracleResolver<O>(RefCell<O>);

impl<O> OracleResolver<O> {
    pub fn new(oracle: O) -> Self {
        Self(RefCell::new(oracle))
    }

    pub fn into_inner(self) -> O {
        self.0.into_inner()
    }
}

impl<O: WavmioOracle> PreimageResolver for OracleResolver<O> {
    fn resolve_typed_preimage(
        &self,
        preimage_type: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        Ok(self
            .0
            .borrow_mut()
            .resolve_typed_preimage(host_type(preimage_type), hash))
    }
}

/// The two enums agree on discriminants; spelling the match out keeps a new
/// variant on either side from being silently mis-sent to the host.
fn host_type(preimage_type: PreimageType) -> arb_wavmio::PreimageType {
    match preimage_type {
        PreimageType::Keccak256 => arb_wavmio::PreimageType::Keccak256,
        PreimageType::Sha2_256 => arb_wavmio::PreimageType::Sha2_256,
        PreimageType::EthVersionedHash => arb_wavmio::PreimageType::EthVersionedHash,
        PreimageType::DaCertificate => arb_wavmio::PreimageType::DACertificate,
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::B256;
    use arb_wavmio::WavmioOracle;
    use mel0_chain_storage::{PreimageResolver, PreimageType};

    use super::*;

    /// Answers every resolution with the hash's first byte repeated, and
    /// records what it was asked, as the host would see it.
    #[derive(Default)]
    struct MockOracle {
        asked: Vec<(u8, B256)>,
    }

    impl WavmioOracle for MockOracle {
        fn last_block_hash(&mut self) -> B256 {
            unimplemented!()
        }
        fn set_last_block_hash(&mut self, _hash: B256) {
            unimplemented!()
        }
        fn set_send_root(&mut self, _root: B256) {
            unimplemented!()
        }
        fn inbox_position(&mut self) -> u64 {
            unimplemented!()
        }
        fn set_inbox_position(&mut self, _pos: u64) {
            unimplemented!()
        }
        fn position_within_message(&mut self) -> u64 {
            unimplemented!()
        }
        fn set_position_within_message(&mut self, _pos: u64) {
            unimplemented!()
        }
        fn read_inbox_message(&mut self, _msg_num: u64) -> Vec<u8> {
            unimplemented!()
        }
        fn read_delayed_inbox_message(&mut self, _seq_num: u64) -> Vec<u8> {
            unimplemented!()
        }
        fn resolve_typed_preimage(&mut self, ty: arb_wavmio::PreimageType, hash: B256) -> Vec<u8> {
            self.asked.push((u8::from(ty), hash));
            vec![hash[0]; 3]
        }
        fn validate_certificate(&mut self, _ty: arb_wavmio::PreimageType, _hash: B256) -> bool {
            unimplemented!()
        }
    }

    #[test]
    fn resolves_through_the_oracle() {
        let resolver = OracleResolver::new(MockOracle::default());
        let hash = B256::repeat_byte(0x5a);
        let bytes = resolver
            .resolve_typed_preimage(PreimageType::Keccak256, hash)
            .unwrap();
        assert_eq!(bytes, vec![0x5a; 3]);
        assert_eq!(resolver.into_inner().asked, vec![(0, hash)]);
    }

    #[test]
    fn maps_every_preimage_type_onto_the_host_discriminant() {
        let resolver = OracleResolver::new(MockOracle::default());
        let hash = B256::ZERO;
        for ty in [
            PreimageType::Keccak256,
            PreimageType::Sha2_256,
            PreimageType::EthVersionedHash,
            PreimageType::DaCertificate,
        ] {
            resolver.resolve_typed_preimage(ty, hash).unwrap();
        }
        let asked: Vec<u8> = resolver
            .into_inner()
            .asked
            .into_iter()
            .map(|(ty, _)| ty)
            .collect();
        assert_eq!(asked, vec![0, 1, 2, 3]);
    }
}
