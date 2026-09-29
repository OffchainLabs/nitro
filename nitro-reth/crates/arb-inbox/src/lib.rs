// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

pub mod backend;

mod sequencer_message;

pub use sequencer_message::{
    DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE, InvalidSequencerMessage, SequencerMessage,
};
