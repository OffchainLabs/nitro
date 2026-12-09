// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Letting the database read through the `wavmio` host.
//!
//! The host oracle is infallible (a missing preimage traps the machine). This
//! adapter bridges it to the fallible resolver trait.

use alloy_primitives::B256;
use arb_wavmio::WavmioOracle;

use crate::{PreimageError, PreimageResolver, PreimageType};

/// A `WavmioOracle` seen as a `PreimageResolver`.
#[derive(Debug)]
pub struct OracleResolver<O>(O);

impl<O> OracleResolver<O> {
    pub fn new(oracle: O) -> Self {
        Self(oracle)
    }

    pub fn into_inner(self) -> O {
        self.0
    }
}

impl<O: WavmioOracle> PreimageResolver for OracleResolver<O> {
    fn resolve_typed_preimage(
        &self,
        preimage_type: PreimageType,
        hash: B256,
    ) -> Result<Vec<u8>, PreimageError> {
        Ok(self.0.resolve_typed_preimage(preimage_type, hash))
    }
}

#[cfg(test)]
mod tests {
    use std::cell::RefCell;

    use alloy_primitives::{Address, B256};
    use arb_wavmio::WavmioOracle;

    use super::*;
    use crate::{PreimageResolver, PreimageType};

    /// Answers every resolution with the hash's first byte repeated, and
    /// records what it was asked, as the host would see it.
    #[derive(Default)]
    struct MockOracle {
        asked: RefCell<Vec<(u8, B256)>>,
    }

    impl WavmioOracle for MockOracle {
        fn last_block_hash(&self) -> B256 {
            unimplemented!()
        }
        fn set_last_block_hash(&mut self, _hash: B256) {
            unimplemented!()
        }
        fn set_send_root(&mut self, _root: B256) {
            unimplemented!()
        }
        fn target_parent_chain_block_hash(&self) -> B256 {
            unimplemented!()
        }
        fn mel_config_address(&self) -> Address {
            unimplemented!()
        }
        fn inbox_position(&self) -> u64 {
            unimplemented!()
        }
        fn set_inbox_position(&mut self, _pos: u64) {
            unimplemented!()
        }
        fn position_within_message(&self) -> u64 {
            unimplemented!()
        }
        fn set_position_within_message(&mut self, _pos: u64) {
            unimplemented!()
        }
        fn read_inbox_message(&self, _msg_num: u64) -> Vec<u8> {
            unimplemented!()
        }
        fn read_delayed_inbox_message(&self, _seq_num: u64) -> Vec<u8> {
            unimplemented!()
        }
        fn resolve_typed_preimage(&self, ty: PreimageType, hash: B256) -> Vec<u8> {
            self.asked.borrow_mut().push((u8::from(ty), hash));
            vec![hash[0]; 3]
        }
        fn validate_certificate(&self, _ty: PreimageType, _hash: B256) -> bool {
            unimplemented!()
        }
    }

    #[test]
    fn forwards_every_preimage_type_to_the_host() {
        let resolver = OracleResolver::new(MockOracle::default());
        let hash = B256::ZERO;
        for ty in [
            PreimageType::Keccak256,
            PreimageType::Sha2_256,
            PreimageType::EthVersionedHash,
            PreimageType::DACertificate,
        ] {
            resolver.resolve_typed_preimage(ty, hash).unwrap();
        }
        let asked: Vec<u8> = resolver
            .into_inner()
            .asked
            .into_inner()
            .into_iter()
            .map(|(ty, _)| ty)
            .collect();
        assert_eq!(asked, vec![0, 1, 2, 3]);
    }
}
