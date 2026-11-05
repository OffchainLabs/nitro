// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Stylus user programs, hosted as coroutines beside replay's own.
//!
//! Each program call becomes a [`StylusCoroutine`]. Its hostios are served by [`host`] through
//! a [`HostioInfo`] view over the instance's [`StylusEnv`]. Whenever a hostio needs chain
//! state, the [`ReplayRequestor`] posts an [`EvmRequest`] on the shared [`EvmChannel`] and
//! suspends the coroutine; replay answers with an [`EvmResponse`] and resumes it.

mod channel;
mod coroutine;
mod env;
mod host;
mod requestor;

pub use channel::{EvmChannel, EvmRequest, EvmResponse};
pub use coroutine::{EntrypointResult, ResumeInput, StylusCoroutine, Suspend};
pub use env::{HostioInfo, StylusEnv};
pub use requestor::ReplayRequestor;
