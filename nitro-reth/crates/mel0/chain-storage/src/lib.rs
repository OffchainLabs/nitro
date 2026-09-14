// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Reading the inbox accumulators out of parent-chain contract storage.
//!
//! Under MEL0 the replay machine is no longer handed batch and delayed-message
//! bytes. It reads the Bridge's `sequencerInboxAccs` and `delayedInboxAccs`
//! arrays itself, as of one pinned parent-chain block, by walking the state
//! trie from that block's state root. Every node of that walk has to come from
//! somewhere: a preimage oracle, keyed by hash, populated ahead of time by a
//! node that made the same reads over `eth_getProof`.
//!
//! This crate is the half both sides share — the storage layout, and the
//! recording that turns a proof into oracle contents. It performs no IO and
//! compiles to wasm, so the replay side can link it too.
//!
//! What a recorded set must be sufficient for:
//!
//! ```text
//! header.state_root -> account leaf at keccak256(address) -> TrieAccount.storage_root
//!                   -> storage leaf at keccak256(slot)    -> RLP(value)
//! ```

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

mod record;
mod slots;
mod trie;

/// Trie builders and the assertion helpers that check a recorded preimage
/// set, for this crate's tests and downstream crates'.
#[cfg(any(test, feature = "test-utils"))]
pub mod test_utils;

// The preimage types are `arb-da-provider`'s: recording DA and blob batch
// payloads goes through its readers, which hand back this same map, so a
// second definition here would only put a conversion at that boundary.
pub use arb_da_provider::{PreimageType, Preimages, record_preimage};
pub use record::{
    ChainStorageError, ChainStorageFetcher, record_header_preimage, verify_and_record_proof,
};
pub use slots::{
    BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_ROLLUP_ADDR_SLOT,
    BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, array_element_slot, slot_key, slot_value_to_u64,
};
pub use trie::{TrieWalkError, resolve};
