// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! State reads for `replay.wasm`: a revm [`Database`](revm::Database) answered
//! from preimages alone.
//!
//! The replay machine has no state provider. Every account, slot, code blob
//! and ancestor header it needs comes back from the `wavmio` preimage oracle,
//! one hash at a time, and the trie walking that a node's storage layer does
//! for free is done here. Go's `cmd/replay/db.go` is the precedent; the walk
//! itself is `mel0-chain-storage`'s.

#![cfg_attr(not(test), warn(unused_crate_dependencies))]
