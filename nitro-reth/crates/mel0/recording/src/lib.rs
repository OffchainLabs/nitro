// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Recording the preimages a MEL0 replay needs to read the inbox accumulators.
//!
//! A replay resolves trie nodes by hash from a preimage oracle; this crate
//! fills that oracle by making the same reads over `eth_getProof`, checking
//! what the node serves before recording it. The layout and the walk itself
//! live in [`mel0_chain_storage`] (no IO, wasm), which the replay links too.
//!
//! [`read_and_record_bridge_accumulators`] records one block's accumulator
//! access — header, lengths, requested elements — in a single `eth_getProof`.

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

use alloy_primitives::B256;

/// An in-memory parent chain for tests, here and (via `test-utils`) downstream.
#[cfg(any(test, feature = "test-utils"))]
mod mock;
/// Public so implementors of [`ParentChainProofReader`] can name
/// [`parent_chain::Result`].
pub mod parent_chain;
mod proof;
mod recorder;

pub use mel0_chain_storage::AccumulatorReads;
#[cfg(any(test, feature = "test-utils"))]
pub use mock::{MockProofReader, ProofCall};
pub use parent_chain::{ParentChainError, ParentChainProofReader, RpcProofReader};
pub use proof::{ProofError, record_header, record_trie_storage_proof};
pub use recorder::read_and_record_bridge_accumulators;

/// Something went wrong while recording.
#[derive(Debug, thiserror::Error)]
pub enum RecordingError {
    /// A parent-chain read failed.
    #[error(transparent)]
    ParentChain(#[from] ParentChainError),

    /// A proof or header did not check out, so nothing was recorded from it.
    #[error(transparent)]
    Proof(#[from] ProofError),

    /// The block to record against does not exist on the parent chain.
    #[error("parent chain has no block {block_hash}")]
    MissingHeader { block_hash: B256 },

    /// The node answered with a different block than the one requested.
    #[error("asked the parent chain for block {requested}, got {returned}")]
    WrongHeader { requested: B256, returned: B256 },
}
