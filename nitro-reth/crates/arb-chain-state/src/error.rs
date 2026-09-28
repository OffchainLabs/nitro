// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use alloy_primitives::B256;
use mel0_chain_storage::{PreimageError, StorageReadError};
use revm::{database_interface::DBErrorMarker, primitives::BLOCK_HASH_HISTORY};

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

    /// The bytes under `code_hash` are not bytecode revm can load. Only an
    /// EIP-7702 delegation prefix with the wrong length trips this today.
    #[error("code preimage for {code_hash} is not valid bytecode: {message}")]
    MalformedCode { code_hash: B256, message: String },

    /// Only ancestors of the last block have hashes to serve.
    #[error("block {number} is ahead of the last block {last_number}")]
    NotAnAncestor { number: u64, last_number: u64 },

    /// Nothing asks past `BLOCKHASH`'s window: the executor fills exactly
    /// that window before a block runs, and revm zeroes older numbers before
    /// they reach a database. Walking further would only serve a caller that
    /// is confused about which block it is on.
    #[error(
        "block {number} is {BLOCK_HASH_HISTORY} or more blocks behind the last block {last_number}"
    )]
    BeyondHistory { number: u64, last_number: u64 },
}

impl DBErrorMarker for BlockStateError {}
