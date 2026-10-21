// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

pub mod host_env;
pub mod platform;
pub mod wasm_module;
pub mod yielder;

use caller_env::wavmio::WavmioError;
use thiserror::Error;

/// A failure inside a host function, carried across the wasm frames back to the runtime.
#[derive(Error, Debug)]
pub enum Escape {
    #[error("wavmio error: `{0}`")]
    Wavmio(#[from] WavmioError),
}
