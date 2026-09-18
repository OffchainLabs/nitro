// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Reading the inbox accumulators out of parent-chain contract storage.
//!
//! A MEL0 replay reads the Bridge's `sequencerInboxAccs` and `delayedInboxAccs`
//! out of the state trie at a pinned block, resolving every node from a keccak
//! preimage oracle that a node populated ahead of time via `eth_getProof`.
//!
//! This crate is the replay's half: where the accumulators sit in storage, and
//! how to read them from oracle contents through a [`PreimageResolver`], which
//! is a map natively and the `ReadPreImage` host-io in the machine. No IO;
//! compiles to wasm. Turning a node's `eth_getProof` answers into oracle
//! contents is the recording side's job, in `mel0-recording`.
//!
//! ```text
//! header.state_root -> account leaf at keccak256(address) -> TrieAccount.storage_root
//!                   -> storage leaf at keccak256(slot)    -> RLP(value)
//! ```

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

mod preimage;
mod read;
mod slots;
mod trie;

/// Trie builders and assertion helpers for tests, here and downstream.
#[cfg(any(test, feature = "test-utils"))]
pub mod test_utils;

// Shared with `arb-da-provider`, whose DA readers return the same map.
pub use arb_da_provider::{PreimageType, Preimages, record_preimage};
pub use preimage::{PreimageError, PreimageResolver};
pub use read::{
    AccumulatorReader, AccumulatorReads, StorageReadError, storage_root_of, storage_word,
};
pub use slots::{
    BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_ROLLUP_ADDR_SLOT,
    BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, array_element_slot, slot_key, slot_value_to_u64,
};
pub use trie::{TrieWalkError, resolve};
