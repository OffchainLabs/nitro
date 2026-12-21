// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::path::PathBuf;

use alloy_primitives::B256;

#[derive(Debug, thiserror::Error)]
pub enum FreezerError {
    #[error("{action} {}: {source}", path.display())]
    Io {
        action: &'static str,
        path: PathBuf,
        #[source]
        source: std::io::Error,
    },
    #[error("freezer index {} has an invalid size {size}", path.display())]
    InvalidIndexSize { path: PathBuf, size: u64 },
    #[error("freezer table {table} has no item {number} (tail {tail}, items {item_count})")]
    MissingItem {
        table: &'static str,
        number: u64,
        tail: u64,
        item_count: u64,
    },
    #[error("freezer table {table} has a corrupt index for item {number}")]
    CorruptIndex { table: &'static str, number: u64 },
    #[error("decompress item {number} of freezer table {table}: {source}")]
    Decompression {
        table: &'static str,
        number: u64,
        #[source]
        source: snap::Error,
    },
    #[error("decode freezer header {number}: {source}")]
    HeaderDecode {
        number: u64,
        #[source]
        source: alloy_rlp::Error,
    },
    #[error("freezer item {number} is header of block {header_number}")]
    HeaderNumber { number: u64, header_number: u64 },
    #[error("freezer hash {number} has {len} bytes")]
    HashLength { number: u64, len: usize },
    #[error("freezer header {number} hash mismatch: expected {expected}, got {got}")]
    HeaderHashMismatch {
        number: u64,
        expected: B256,
        got: B256,
    },
}
