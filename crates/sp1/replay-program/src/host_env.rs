// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use caller_env::{
    ExecEnv, GoRuntimeState,
    wasmer_traits::{HasMemory, WasmerMem},
    wavmio::HasInput,
};
use corosensei::Yielder;
use once_cell::unsync::Lazy;
use rand::Rng;
use replay_io::recv::ValidationPayload;
use validation::ValidationInput;
use wasmer::{FunctionEnvMut, Memory};

use crate::{
    Escape, platform,
    yielder::{SendYielder, YieldRequest},
};

/// Data attached to the wasmer `FunctionEnv`, shared by all host functions.
pub struct HostEnv {
    /// `None` until instantiation: it has to be set later.
    memory: Option<Memory>,
    pub go_state: GoRuntimeState,
    input: Lazy<ValidationInput>,
    /// Suspends replay's coroutine back to the event loop. Unused until the stylus hostios
    /// arrive (NIT-6138): nothing yields yet.
    #[allow(dead_code)]
    yielder: SendYielder,
}

fn read_input() -> ValidationInput {
    match replay_io::recv::validation_payload() {
        ValidationPayload::Bootload => platform::exit(0),
        ValidationPayload::Input(bytes) => {
            ValidationInput::from_bytes(bytes).expect("parse input file")
        }
    }
}

impl HostEnv {
    pub fn new(yielder: &Yielder<(), YieldRequest>) -> Self {
        Self {
            memory: None,
            go_state: GoRuntimeState::default(),
            input: Lazy::new(read_input),
            yielder: SendYielder::new(yielder),
        }
    }

    pub(crate) fn set_memory(&mut self, memory: Memory) {
        assert!(self.memory.is_none());
        self.memory = Some(memory);
    }

    pub fn validation_input(&self) -> &ValidationInput {
        &self.input
    }

    pub fn input_initialized(&self) -> bool {
        Lazy::get(&self.input).is_some()
    }
}

impl HasMemory for HostEnv {
    fn memory(&self) -> Memory {
        self.memory.clone().expect("memory not set in HostEnv")
    }
}

impl ExecEnv for HostEnv {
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
        platform::print_string(bytes);
    }
}

impl HasInput for HostEnv {
    type Escape = Escape;

    fn input(&mut self) -> Result<&mut ValidationInput, Escape> {
        Ok(&mut *self.input)
    }
}

/// Extracts (WasmerMem, &mut HostEnv) from a FunctionEnvMut in place.
pub(crate) fn sp1_env<'a>(
    ctx: &'a mut FunctionEnvMut<'_, HostEnv>,
) -> (WasmerMem<'a>, &'a mut HostEnv) {
    let memory = ctx.data().memory();
    let (data, store) = ctx.data_and_store_mut();
    (WasmerMem::new(memory, store), data)
}
