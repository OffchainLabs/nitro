// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! arb-mel: sequencer batch wire-format encoding and decoding.
//!
//! The batch format is independent of how messages are extracted. MEL0's proof-data
//! provider reconstructs batch bytes from Bridge accumulator preimages and reuses these
//! utilities to do it.
//!
//! TODO(NIT-5724): the proof-data provider is the intended consumer. Until it lands these
//! utilities have no in-tree caller and are kept for it.

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

use alloy_primitives::B256;
use alloy_rpc_types_eth::Log;

mod error;
mod parse_sequencer_message;
mod serialize_batch;
#[cfg(test)]
mod test_utils;
mod types;

pub use error::MelError;
pub use parse_sequencer_message::{
    DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE, MAX_SEGMENTS_PER_SEQUENCER_MESSAGE, SequencerMessage,
};
pub use serialize_batch::SequencerBatchData;
pub use types::*;

/// Parent-chain log source. `serialize_batch` reads the transaction and event logs backing a
/// batch through this trait, so implementations own all network access.
pub trait LogsFetcher {
    fn logs_for_block_hash(&self, block_hash: B256) -> Result<Vec<Log>, MelError>;
    fn logs_for_tx_index(&self, block_hash: B256, tx_index: u64) -> Result<Vec<Log>, MelError>;
}
