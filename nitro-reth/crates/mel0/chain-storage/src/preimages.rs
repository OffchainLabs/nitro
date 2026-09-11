// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The preimages a replay machine resolves hashes against.

use std::collections::HashMap;

use alloy_primitives::B256;

/// Identifies the hashing scheme a preimage is keyed under.
///
/// Mirrors Nitro's `arbutil.PreimageType`; the discriminants are the values
/// that go over the wire.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
#[repr(u8)]
pub enum PreimageType {
    Keccak256 = 0,
    Sha2_256 = 1,
    EthVersionedHash = 2,
    DaCertificate = 3,
}

/// Preimages by hashing scheme, then by hash.
pub type Preimages = HashMap<PreimageType, HashMap<B256, Vec<u8>>>;

/// Files `value` under the hash a replay will ask for it by.
///
/// The caller supplies the hash because it is usually already computed; it must
/// be the hash *of* `value` under `ty`, or the replay will never find it.
pub fn record_preimage(preimages: &mut Preimages, ty: PreimageType, hash: B256, value: Vec<u8>) {
    preimages.entry(ty).or_default().insert(hash, value);
}
