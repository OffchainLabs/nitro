// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! ArbOS storage layout primitives — subspace keys and slot derivation.

use alloy_primitives::{B256, U256, keccak256};

// Root subspace IDs partitioning the ArbOS state trie.
pub const L1_PRICING_SUBSPACE: &[u8] = &[0];
pub const L2_PRICING_SUBSPACE: &[u8] = &[1];
pub const RETRYABLES_SUBSPACE: &[u8] = &[2];
pub const ADDRESS_TABLE_SUBSPACE: &[u8] = &[3];
pub const CHAIN_OWNER_SUBSPACE: &[u8] = &[4];
pub const SEND_MERKLE_SUBSPACE: &[u8] = &[5];
pub const BLOCKHASHES_SUBSPACE: &[u8] = &[6];
pub const CHAIN_CONFIG_SUBSPACE: &[u8] = &[7];
pub const PROGRAMS_SUBSPACE: &[u8] = &[8];
pub const FEATURES_SUBSPACE: &[u8] = &[9];
pub const NATIVE_TOKEN_SUBSPACE: &[u8] = &[10];
pub const TRANSACTION_FILTERER_SUBSPACE: &[u8] = &[11];

// Root-level field offsets.
pub const VERSION_OFFSET: u64 = 0;
pub const UPGRADE_VERSION_OFFSET: u64 = 1;
pub const UPGRADE_TIMESTAMP_OFFSET: u64 = 2;
pub const NETWORK_FEE_ACCOUNT_OFFSET: u64 = 3;
pub const CHAIN_ID_OFFSET: u64 = 4;
pub const GENESIS_BLOCK_NUM_OFFSET: u64 = 5;
pub const INFRA_FEE_ACCOUNT_OFFSET: u64 = 6;
pub const BROTLI_COMPRESSION_LEVEL_OFFSET: u64 = 7;
pub const NATIVE_TOKEN_ENABLED_FROM_TIME_OFFSET: u64 = 8;
pub const TRANSACTION_FILTERING_ENABLED_FROM_TIME_OFFSET: u64 = 9;
pub const FILTERED_FUNDS_RECIPIENT_OFFSET: u64 = 10;
pub const COLLECT_TIPS_OFFSET: u64 = 11;

/// Partition keys within the programs subspace.
pub mod programs {
    pub const PARAMS_KEY: &[u8] = &[0];
    pub const PROGRAM_DATA_KEY: &[u8] = &[1];
    pub const MODULE_HASHES_KEY: &[u8] = &[2];
    pub const DATA_PRICER_KEY: &[u8] = &[3];
    pub const CACHE_MANAGERS_KEY: &[u8] = &[4];
    pub const ACTIVATION_GAS_KEY: &[u8] = &[5];
    pub const ACTIVATORS_KEY: &[u8] = &[6];
    pub const DEACTIVATORS_KEY: &[u8] = &[7];
}

pub const ROOT_STORAGE_KEY: &[u8] = &[];

/// Compute the EVM storage slot for an ArbOS field at a given offset
/// within a storage scope defined by `storage_key`.
///
/// Computes `keccak256(storage_key || key[0..31]) || key[31]`.
pub fn map_slot(storage_key: &[u8], offset: u64) -> U256 {
    const BOUNDARY: usize = 31;

    let mut key_bytes = [0u8; 32];
    key_bytes[24..32].copy_from_slice(&offset.to_be_bytes());

    let mut buf = [0u8; 64];
    let sk_len = storage_key.len();
    buf[..sk_len].copy_from_slice(storage_key);
    buf[sk_len..sk_len + BOUNDARY].copy_from_slice(&key_bytes[..BOUNDARY]);
    let h = keccak256(&buf[..sk_len + BOUNDARY]);

    let mut mapped = [0u8; 32];
    mapped[..BOUNDARY].copy_from_slice(&h.0[..BOUNDARY]);
    mapped[BOUNDARY] = key_bytes[BOUNDARY];
    U256::from_be_bytes(mapped)
}

/// Compute the EVM storage slot for a B256 key within a storage scope.
pub fn map_slot_b256(storage_key: &[u8], key: &B256) -> U256 {
    const BOUNDARY: usize = 31;

    let mut buf = [0u8; 64];
    let sk_len = storage_key.len();
    buf[..sk_len].copy_from_slice(storage_key);
    buf[sk_len..sk_len + BOUNDARY].copy_from_slice(&key.0[..BOUNDARY]);
    let h = keccak256(&buf[..sk_len + BOUNDARY]);

    let mut mapped = [0u8; 32];
    mapped[..BOUNDARY].copy_from_slice(&h.0[..BOUNDARY]);
    mapped[BOUNDARY] = key.0[BOUNDARY];
    U256::from_be_bytes(mapped)
}

/// Derive a subspace storage key from a parent key and child key bytes.
///
/// Computes `keccak256(parent_key || sub_key)`.
pub fn derive_subspace_key(parent_key: &[u8], sub_key: &[u8]) -> B256 {
    let p_len = parent_key.len();
    let s_len = sub_key.len();
    if p_len + s_len <= 64 {
        let mut buf = [0u8; 64];
        buf[..p_len].copy_from_slice(parent_key);
        buf[p_len..p_len + s_len].copy_from_slice(sub_key);
        keccak256(&buf[..p_len + s_len])
    } else {
        let mut v = Vec::with_capacity(p_len + s_len);
        v.extend_from_slice(parent_key);
        v.extend_from_slice(sub_key);
        keccak256(&v)
    }
}

/// Compute a root-level ArbOS state slot.
#[inline]
pub fn root_slot(offset: u64) -> U256 {
    map_slot(ROOT_STORAGE_KEY, offset)
}

/// Compute a slot within a subspace of the root ArbOS state.
pub fn subspace_slot(subspace_key: &[u8], offset: u64) -> U256 {
    let sub_storage_key = derive_subspace_key(ROOT_STORAGE_KEY, subspace_key);
    map_slot(sub_storage_key.as_slice(), offset)
}

fn l2_pricing_subspace() -> B256 {
    derive_subspace_key(ROOT_STORAGE_KEY, L2_PRICING_SUBSPACE)
}

const GAS_CONSTRAINTS_SUBKEY: &[u8] = &[0];

fn l2_vector_key(sub_key: &[u8]) -> B256 {
    derive_subspace_key(l2_pricing_subspace().as_slice(), sub_key)
}

fn vector_element_key(vector_key: &B256, index: u64) -> B256 {
    derive_subspace_key(vector_key.as_slice(), &index.to_be_bytes())
}

/// Slot for field `offset` within element `index` of a vector.
pub fn vector_element_field(vector_key: &B256, index: u64, offset: u64) -> U256 {
    let elem = vector_element_key(vector_key, index);
    map_slot(elem.as_slice(), offset)
}

/// Gas constraints vector key (L2 pricing subspace).
pub fn gas_constraints_vec_key() -> B256 {
    l2_vector_key(GAS_CONSTRAINTS_SUBKEY)
}
