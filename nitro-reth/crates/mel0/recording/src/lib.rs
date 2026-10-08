// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Recording the preimages a MEL0 replay needs to read the inbox accumulators,
//! starting from the MEL config address.
//!
//! Fills the replay's oracle by making the same reads over `eth_getProof`,
//! checking what the node serves before recording it. The layout and the walk
//! live in [`mel0_chain_storage`] and `arb_chain_state`, which the replay links too.

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

use alloy_primitives::B256;

/// An in-memory parent chain, for tests here and downstream.
#[cfg(any(test, feature = "test-utils"))]
mod mock;
/// Public so implementors can name [`parent_chain::Result`].
pub mod parent_chain;
mod proof;
mod recorder;

pub use mel0_chain_storage::{AccumulatorReads, ReadError};
#[cfg(any(test, feature = "test-utils"))]
pub use mock::{MockProofReader, ProofCall};
pub use parent_chain::{ParentChainError, ParentChainProofReader, RpcProofReader};
pub use proof::{ProofError, record_header, record_trie_storage_proof};
pub use recorder::read_and_record;

/// Something went wrong while recording.
#[derive(Debug, thiserror::Error)]
pub enum RecordingError {
    /// A parent-chain read failed.
    #[error(transparent)]
    ParentChain(#[from] ParentChainError),

    /// A proof or header did not check out; nothing was recorded.
    #[error(transparent)]
    Proof(#[from] ProofError),

    /// The recording passed its proof checks but does not answer the request
    /// when read back as a replay would: a read it cannot settle, or a MEL
    /// config that names no Bridge a replay would accept.
    #[error("recorded preimages do not read back: {0}")]
    ReadBack(#[source] ReadError),

    /// No such block on the parent chain.
    #[error("parent chain has no block {block_hash}")]
    MissingHeader { block_hash: B256 },

    /// The node answered with a different block.
    #[error("asked the parent chain for block {requested}, got {returned}")]
    WrongHeader { requested: B256, returned: B256 },
}
