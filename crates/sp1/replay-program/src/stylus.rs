// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Stylus user programs, hosted as coroutines beside replay's own.
//!
//! Each program call becomes a [`StylusCoroutine`]. Its hostios are served by [`host`] through
//! an [`InstanceView`] over the instance's [`StylusEnv`]. Whenever a hostio needs chain
//! state, the [`ReplayRequestor`] suspends the coroutine carrying an [`EvmRequest`]; replay
//! answers by resuming it with an [`EvmResponse`].

mod coroutine;
mod env;
mod host;
mod requestor;

pub use coroutine::{
    EntrypointResult, EvmRequest, EvmResponse, ProgramResult, StylusCoroutine, Suspend,
};
pub use env::{InstanceView, StylusEnv};
pub use requestor::ReplayRequestor;
