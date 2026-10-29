// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

pub mod host_env;
pub mod platform;
pub mod programs;
pub mod stylus;
pub mod wasm_module;
pub mod yielder;

use arbutil::{Bytes20, Bytes32, evm::api::Gas};
use caller_env::wavmio::WavmioError;
use prover::programs::config::{CompileConfig, StylusConfig};
use thiserror::Error;

pub use crate::wasm_module::run;

/// Stack size for the coroutines hosting wasm execution.
pub const STACK_SIZE: usize = 1024 * 1024;

pub type MaybeEscape = Result<(), Escape>;

/// A failure inside a host function, carried across the wasm frames back to the runtime.
#[derive(Error, Debug)]
pub enum Escape {
    #[error("wavmio error: `{0}`")]
    Wavmio(#[from] WavmioError),
}

pub struct JitConfig {
    pub stylus: StylusConfig,
    pub compile: CompileConfig,
}

pub struct CallInputs {
    pub contract: Bytes20,
    pub input: Vec<u8>,
    pub gas_left: Gas,
    pub gas_req: Gas,
    pub value: Option<Bytes32>,
}
