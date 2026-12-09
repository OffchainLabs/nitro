// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! What block production takes, what it returns, and how it fails.

use alloy_consensus::Header;
use alloy_primitives::B256;
use arb_primitives::{ArbReceipt, signed_tx::ArbTransactionSigned};
use arbos::{header::BlockDerivation, parse_l2::ParsedTransaction, types::MessageWithMetadata};
use revm::database::BundleState;

pub struct BlockInput<'a> {
    pub message: &'a MessageWithMetadata,
    pub parsed: &'a [ParsedTransaction],
    pub parent_hash: B256,
    pub parent_extra_data: &'a [u8],
    pub derived: &'a BlockDerivation,
    pub provisional: &'a Header,
    pub l2_block_hashes: &'a [(u64, B256)],
}

pub struct ExecutedBody {
    pub transactions: Vec<ArbTransactionSigned>,
    pub receipts: Vec<ArbReceipt>,
    pub gas_used: u64,
    pub bundle: BundleState,
}

/// Result of producing a block.
#[derive(Debug, Clone)]
pub struct ProducedBlock {
    /// Hash of the produced block.
    pub block_hash: B256,
    /// Send root from the block's extra_data.
    pub send_root: B256,
}

/// Error type for block production.
#[derive(Debug, thiserror::Error)]
pub enum BlockProducerError {
    #[error("state access: {0}")]
    StateAccess(String),
    #[error("execution: {0}")]
    Execution(String),
    #[error("storage: {0}")]
    Storage(String),
    #[error("parse: {0}")]
    Parse(String),
    #[error("unexpected: {0}")]
    Unexpected(String),
}
