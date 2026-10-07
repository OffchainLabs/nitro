// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! State reads for `replay.wasm`: a revm [`Database`](revm::Database) answered
//! from preimages alone, doing the trie walking a state provider would.
//! Go's `cmd/replay/db.go` is the precedent; the walk is `mel0-chain-storage`'s.

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

mod cache;
mod db;
mod error;
mod oracle;
#[cfg(test)]
mod test_support;

pub use cache::CachingResolver;
pub use db::BlockStateDb;
pub use error::BlockStateError;
// The traits a caller needs to build or implement a resolver.
pub use mel0_chain_storage::{PreimageError, PreimageResolver, PreimageType, Preimages};
pub use oracle::OracleResolver;
