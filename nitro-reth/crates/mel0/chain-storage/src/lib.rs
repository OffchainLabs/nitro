// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Reading the inbox accumulators out of parent-chain contract storage, and
//! the batch and delayed message bytes they commit to.
//!
//! The replay's half: where the Bridge's `sequencerInboxAccs` and
//! `delayedInboxAccs` sit, and how to reach them from a [`PreimageResolver`] —
//! a map natively, the `ReadPreImage` host-io in the machine. No IO, so it
//! compiles to wasm. Filling that oracle is `mel0-recording`'s job for the
//! accumulators, Go's `RecordInboxPreimages` for the messages.
//!
//! ```text
//! header.state_root -> account leaf at keccak256(address) -> TrieAccount.storage_root
//!                   -> storage leaf at keccak256(slot)    -> RLP(value)
//! ```

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

mod messages;
mod preimage;
mod read;
mod slots;
mod trie;

/// Trie builders and assertions, for tests here and downstream.
#[cfg(any(test, feature = "test-utils"))]
pub mod test_utils;

// Shared with `arb-da-provider`, whose DA readers return the same map.
pub use arb_da_provider::{PreimageType, Preimages, record_preimage};
pub use messages::MessageReadError;
pub use preimage::{PreimageError, PreimageResolver};
pub use read::{
    AccumulatorReader, AccumulatorReads, AccumulatorRequest, StorageReadError, resolve_header,
    storage_root_of, storage_word, trie_account_of,
};
pub use slots::{
    BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_ROLLUP_ADDR_SLOT,
    BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, array_element_slot, slot, slot_to_u64,
};
pub use trie::TrieWalkError;
