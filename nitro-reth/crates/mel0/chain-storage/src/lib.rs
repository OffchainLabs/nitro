// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Reading the inbox accumulators out of parent-chain contract storage, and
//! the batch and delayed message bytes they commit to.
//!
//! The replay's half: where the Bridge's `sequencerInboxAccs` and
//! `delayedInboxAccs` sit, which Bridge the MEL config names, and how to read
//! them from a pinned parent-chain block through `arb-chain-state`'s preimage
//! walk, given only the block hash and the config address. No IO, so it
//! compiles to wasm. Filling the oracle is `mel0-recording`'s job for the
//! accumulators, `StatelessBlockValidator.RecordInboxPreimages`
//! (`staker/stateless_block_validator.go`) for the messages.

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

mod accumulator;
mod config;
mod error;
mod messages;
mod parent_chain;
mod slots;

/// The Bridge fixture, plus `arb-chain-state`'s trie builders and assertions.
#[cfg(any(test, feature = "test-utils"))]
pub mod test_utils;

pub use accumulator::{AccumulatorReads, AccumulatorRequest};
pub use config::bridge_address;
pub use error::ReadError;
pub use messages::{MessageReadError, delayed_message, sequencer_message};
pub use parent_chain::ParentChainState;
pub use slots::{
    BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_ROLLUP_ADDR_SLOT,
    BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, MEL_CONFIG_BRIDGE_SLOT, array_element_slot, slot,
    slot_to_u64,
};
