// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! MEL0's inbox: `arb-inbox`'s `InboxBackend` over proven parent-chain state.
//! No IO, so it compiles to wasm.

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

#[cfg(test)]
mod fixtures;
mod inbox;

pub use inbox::{InboxError, Mel0Inbox};
