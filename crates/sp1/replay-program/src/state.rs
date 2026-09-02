// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Host-side state shared by replay.wasm's imports.

use caller_env::{ExecEnv, GoRuntimeState, wasmer_traits::HasMemory};
use rand::Rng;
use wasmer::Memory;

/// Data attached to the wasmer `FunctionEnv`, shared by all host functions.
#[derive(Default)]
pub struct CustomEnvData {
    /// `None` until instantiation: it has to be set later.
    memory: Option<Memory>,
    pub go_state: GoRuntimeState,
}

impl CustomEnvData {
    pub(crate) fn set_memory(&mut self, memory: Memory) {
        assert!(self.memory.is_none());
        self.memory = Some(memory);
    }
}

impl HasMemory for CustomEnvData {
    fn memory(&self) -> Memory {
        self.memory
            .clone()
            .expect("memory not set in CustomEnvData")
    }
}

impl ExecEnv for CustomEnvData {
    fn advance_time(&mut self, ns: u64) {
        self.go_state.time += ns;
    }

    fn get_time(&self) -> u64 {
        self.go_state.time
    }

    fn next_rand_u32(&mut self) -> u32 {
        self.go_state.rng.next_u32()
    }

    fn print_string(&mut self, bytes: &[u8]) {
        print!("{}", String::from_utf8_lossy(bytes));
    }
}
