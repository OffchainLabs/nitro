// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

pub mod backend;
pub mod mux;

mod sequencer_message;
#[cfg(test)]
mod test_utils;

pub use sequencer_message::{
    DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE, InvalidSequencerMessage, SequencerMessage,
};
