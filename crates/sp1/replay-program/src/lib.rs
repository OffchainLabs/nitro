// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

pub mod event_loop;
pub mod host_env;
pub mod platform;
pub mod programs;
pub mod replay;
pub mod stylus;
pub mod yielder;

use caller_env::wavmio::WavmioError;
use prover::programs::meter::OutOfInkError;
use thiserror::Error;
use wasmer::MemoryAccessError;

pub use crate::event_loop::run;

/// Stack size for the coroutines hosting wasm execution.
pub const STACK_SIZE: usize = 1024 * 1024;

pub type MaybeEscape = Result<(), Escape>;

/// A failure inside a host function, carried across the wasm frames back to the runtime.
#[derive(Error, Debug)]
pub enum Escape {
    #[error("wavmio error: `{0}`")]
    Wavmio(#[from] WavmioError),
    #[error("failed to access memory: `{0}`")]
    Memory(#[from] MemoryAccessError),
    #[error("internal error: `{0}`")]
    Internal(#[from] eyre::ErrReport),
    #[error("out of ink")]
    OutOfInk(#[from] OutOfInkError),
    #[error("exit early: `{0}`")]
    Exit(u32),
}
