// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use alloy_primitives::B256;
use mel0_chain_storage::{PreimageError, StorageReadError};
use revm::primitives::BLOCK_HASH_HISTORY;
use revm_database_interface::DBErrorMarker;

/// The preimages do not settle a read, or the read asks for something the
/// database cannot have.
///
/// In replay every variant is fatal: a missing preimage means the recording
/// was incomplete, and there is no one to ask for more.
#[derive(Debug, PartialEq, Eq, thiserror::Error)]
pub enum BlockStateError {
    #[error(transparent)]
    Read(#[from] StorageReadError),

    #[error("no code preimage for {code_hash}: {source}")]
    CodeUnresolved {
        code_hash: B256,
        source: PreimageError,
    },

    /// Only ancestors of the last block have hashes to serve.
    #[error("block {number} is ahead of the last block {last_number}")]
    NotAnAncestor { number: u64, last_number: u64 },

    /// The EVM never asks past `BLOCKHASH`'s window, so walking further would
    /// only ever serve a caller that is confused about which block it is on.
    #[error(
        "block {number} is {BLOCK_HASH_HISTORY} or more blocks behind the last block {last_number}"
    )]
    BeyondHistory { number: u64, last_number: u64 },
}

impl DBErrorMarker for BlockStateError {}
