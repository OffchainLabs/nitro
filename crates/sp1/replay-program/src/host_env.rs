// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::collections::BTreeMap;

use bytes::Bytes;
use caller_env::{ExecEnv, GoRuntimeState, wasmer_traits::HasMemory, wavmio::HasInput};
use once_cell::unsync::Lazy;
use rand::Rng;
use replay_io::recv::ValidationPayload;
use validation::ValidationInput;
use wasmer::Memory;

use crate::{Escape, platform, replay::RunLastProgram, stylus::StylusCoroutine, yielder::Yielder};

/// Data attached to the wasmer `FunctionEnv`, shared by all host functions.
pub struct HostEnv {
    /// `None` until instantiation: it has to be set later.
    memory: Option<Memory>,
    pub go_state: GoRuntimeState,
    input: Lazy<ValidationInput>,
    /// Suspends replay's coroutine back to the event loop. Unused until the program-driving
    /// hostios arrive: nothing yields yet.
    #[allow(dead_code)]
    yielder: Yielder<(), RunLastProgram>,
    programs: Vec<StylusCoroutine>,
    /// Compiled program artifacts, moved here out of `input` on first launch: a program called
    /// more than once in a block then shares one buffer instead of copying it per call.
    module_asms: BTreeMap<[u8; 32], Bytes>,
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
    pub fn new(yielder: &corosensei::Yielder<(), RunLastProgram>) -> Self {
        Self {
            memory: None,
            go_state: GoRuntimeState::default(),
            input: Lazy::new(read_input),
            yielder: Yielder::new(yielder),
            programs: Vec::new(),
            module_asms: BTreeMap::new(),
        }
    }

    /// The compiled artifact for `module_hash`, as a buffer every launch of that program shares.
    pub fn module_asm(&mut self, module_hash: &[u8; 32]) -> Option<Bytes> {
        if let Some(asm) = self.input.module_asms.remove(module_hash) {
            self.module_asms.insert(*module_hash, Bytes::from(asm));
        }
        self.module_asms.get(module_hash).cloned()
    }

    /// Registers a launched program and returns its module id; ids count from 1, as wavm's
    /// module indices do.
    pub fn push_program(&mut self, program: StylusCoroutine) -> u32 {
        self.programs.push(program);
        self.programs.len() as u32
    }

    pub fn pop_program(&mut self) {
        self.programs
            .pop()
            .expect("replay pops only programs it launched");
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
