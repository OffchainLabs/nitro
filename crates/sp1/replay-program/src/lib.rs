// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

pub mod host_env;
pub mod platform;
pub mod wasm_module;

use thiserror::Error;
use wasmer::MemoryAccessError;

/// A failure inside a host function, carried across the wasm frames back to the runtime.
#[derive(Error, Debug)]
pub enum Escape {
    #[error("failed to access memory: `{0}`")]
    Memory(MemoryAccessError),
    #[error("internal error: `{0}`")]
    Internal(String),
    #[error("logic error: `{0}`")]
    Logical(String),
}

impl From<caller_env::wavmio::WavmioError> for Escape {
    fn from(e: caller_env::wavmio::WavmioError) -> Self {
        Self::Logical(e.0)
    }
}

impl From<MemoryAccessError> for Escape {
    fn from(err: MemoryAccessError) -> Self {
        Self::Memory(err)
    }
}
