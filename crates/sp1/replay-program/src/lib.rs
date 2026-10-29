// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

pub mod host_env;
pub mod platform;
pub mod programs;
pub mod stylus;
pub mod wasm_module;
pub mod yielder;

use std::ptr::NonNull;

use arbutil::{
    Bytes20, Bytes32,
    evm::api::{Gas, Ink},
};
use caller_env::wavmio::WavmioError;
use prover::programs::config::{CompileConfig, StylusConfig};
use thiserror::Error;
use wasmer_types::RawValue;
use wasmer_vm::VMGlobalDefinition;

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

#[derive(Clone, Copy, Debug)]
pub struct MeterData {
    pub ink_left: NonNull<VMGlobalDefinition>,
    pub ink_status: NonNull<VMGlobalDefinition>,
}

impl MeterData {
    pub fn ink(&self) -> Ink {
        Ink(unsafe { self.ink_left.as_ref().val.u64 })
    }

    pub fn status(&self) -> u32 {
        unsafe { self.ink_status.as_ref().val.u32 }
    }

    pub fn set_ink(&mut self, ink: Ink) {
        unsafe { self.ink_left.as_mut().val = RawValue { u64: ink.0 } }
    }

    pub fn set_status(&mut self, status: u32) {
        unsafe { self.ink_status.as_mut().val = RawValue { u32: status } }
    }
}

/// The data we're pointing to is owned by the stylus instance, whose lifetime covers all uses.
/// Stylus is also single-threaded.
unsafe impl Send for MeterData {}

#[cfg(test)]
mod tests {
    use std::ptr::NonNull;

    use arbutil::evm::api::Ink;
    use wasmer_vm::VMGlobalDefinition;

    use super::MeterData;

    fn leaked_global() -> NonNull<VMGlobalDefinition> {
        NonNull::from(Box::leak(Box::new(VMGlobalDefinition::new())))
    }

    #[test]
    fn meter_data_round_trips_ink_and_status() {
        let mut meter = MeterData {
            ink_left: leaked_global(),
            ink_status: leaked_global(),
        };
        meter.set_ink(Ink(123_456));
        meter.set_status(1);
        assert_eq!(meter.ink(), Ink(123_456));
        assert_eq!(meter.status(), 1);
    }
}
