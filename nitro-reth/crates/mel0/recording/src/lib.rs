// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Recording the preimages a MEL0 replay needs to read the inbox accumulators.
//!
//! A replay machine reads the Bridge's accumulator arrays out of parent-chain
//! storage as of a pinned block, resolving trie nodes by hash from a preimage
//! oracle. Nothing puts them in that oracle, so this crate does: it makes the
//! same reads over `eth_getProof` and records every node they touch.
//!
//! The storage layout, proof verification, and recording all live in
//! [`mel0_chain_storage`], which has no IO and compiles to wasm. This crate is
//! the part that talks to a node.
//!
//! [`record_accumulator_access`] is the entry point.

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

use alloy_primitives::B256;

mod mock;
/// Reading the parent chain. Public so that code implementing
/// [`ParentChainProofReader`] can name its [`parent_chain::Result`] alias.
pub mod parent_chain;
mod recorder;

pub use mock::{MockProofReader, ProofCall};
pub use parent_chain::{ParentChainError, ParentChainProofReader, RpcProofReader};
pub use recorder::{
    AccumulatorReads, ChainStorageRecorder, record_accumulator_access, record_accumulator_access_at,
};

/// Something went wrong while recording.
#[derive(Debug, thiserror::Error)]
pub enum RecordingError {
    /// A parent-chain read failed.
    #[error(transparent)]
    ParentChain(#[from] ParentChainError),

    /// A proof or header could not be recorded as it stands.
    #[error(transparent)]
    ChainStorage(#[from] mel0_chain_storage::ChainStorageError),

    /// The block to record against does not exist on the parent chain.
    #[error("parent chain has no block {block_hash}")]
    MissingHeader { block_hash: B256 },

    /// The node answered with a different block than the one requested.
    #[error("asked the parent chain for block {requested}, got {returned}")]
    WrongHeader { requested: B256, returned: B256 },
}
