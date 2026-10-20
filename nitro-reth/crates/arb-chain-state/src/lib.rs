// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Reading a block's state with nothing but a preimage oracle.
//!
//! ```text
//! header.state_root -> account leaf at keccak256(address) -> TrieAccount.storage_root
//!                   -> storage leaf at keccak256(slot)    -> RLP(value)
//! ```
//!
//! Every step is a hash lookup into a [`PreimageResolver`]: a recorded map
//! natively, the `ReadPreImage` host-io in the machine. Nothing here knows
//! which chain the state belongs to, and nothing does IO, so it compiles to
//! wasm. [`BlockStateDb`] is the one way in: plain account and slot reads for
//! MEL's parent-chain contracts, and the revm [`Database`](revm::Database) view
//! for execution, after Go's `cmd/replay/db.go`. [`CachingResolver`] and
//! [`OracleResolver`] wrap the resolver for the host.

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

use std::collections::HashMap;

use alloy_primitives::B256;

mod db;
mod resolver;
mod state;
mod trie;

/// Trie builders and assertions, for tests here and downstream.
#[cfg(any(test, feature = "test-utils"))]
pub mod test_utils;

pub use arb_wavmio::PreimageType;
pub use db::{BlockStateDb, BlockStateError};
pub use resolver::{CachingResolver, OracleResolver, PreimageError, PreimageResolver};
pub use state::StorageReadError;
pub(crate) use state::{resolve_header, storage_root_of, storage_word, trie_account_of};
pub use trie::{TrieWalkError, read_proof_nodes};

/// Recorded preimages by type and hash: the native [`PreimageResolver`].
pub type Preimages = HashMap<PreimageType, HashMap<B256, Vec<u8>>>;

/// Files `value` under the hash a replay will ask for it by.
pub fn record_preimage(preimages: &mut Preimages, ty: PreimageType, hash: B256, value: Vec<u8>) {
    preimages.entry(ty).or_default().insert(hash, value);
}
