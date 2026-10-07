// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! arb-mel: sequencer batch wire-format decoding.
//!
//! Decodes the canonical bytes of a posted batch into the L2 message segments it carries,
//! recovering data-availability payloads through `arb-da-provider` as the payload's header
//! byte directs. Reconstructing those bytes from the parent chain is nitro's Go
//! `SerializeSequencerInboxBatch`; this crate only reads them.

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

mod error;
mod parse_sequencer_message;
#[cfg(test)]
mod test_utils;

pub use error::{MelError, MelResult};
pub use parse_sequencer_message::{
    DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE, MAX_SEGMENTS_PER_SEQUENCER_MESSAGE, SequencerMessage,
};
