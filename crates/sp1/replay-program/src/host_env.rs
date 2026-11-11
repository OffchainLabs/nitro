// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::collections::BTreeMap;

use arbutil::evm::user::UserOutcomeKind;
use bytes::Bytes;
use caller_env::{ExecEnv, GoRuntimeState, wasmer_traits::HasMemory, wavmio::HasInput};
use once_cell::unsync::Lazy;
use rand::Rng;
use replay_io::recv::ValidationPayload;
use validation::ValidationInput;
use wasmer::Memory;

use crate::{
    Escape, platform,
    replay::RunLastProgram,
    stylus::{EvmRequest, EvmResponse, ProgramResult, StylusCoroutine, Suspend},
    yielder::Yielder,
};

/// Request ids count up from here, as user-host's do.
const REQUEST_ID_BASE: u32 = 0x10000;

/// Data attached to the wasmer `FunctionEnv`, shared by all host functions.
pub struct HostEnv {
    /// `None` until instantiation: it has to be set later.
    memory: Option<Memory>,
    pub go_state: GoRuntimeState,
    input: Lazy<ValidationInput>,
    yielder: Yielder<Option<ProgramResult>, RunLastProgram>,
    programs: Vec<LaunchedProgram>,
    last_request_id: u32,
    /// Compiled program artifacts, moved here out of `input` on first launch: a program called
    /// more than once in a block then shares one buffer instead of copying it per call.
    module_asms: BTreeMap<[u8; 32], Bytes>,
}

/// A launched program and the protocol replay drives it with: one request pending at a time,
/// answered by the response replay sets before it resumes the program.
struct LaunchedProgram {
    coroutine: StylusCoroutine,
    request: Option<EvmRequest>,
    request_id: u32,
    response: Option<EvmResponse>,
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
    pub fn new(yielder: &corosensei::Yielder<Option<ProgramResult>, RunLastProgram>) -> Self {
        Self {
            memory: None,
            go_state: GoRuntimeState::default(),
            input: Lazy::new(read_input),
            yielder: Yielder::new(yielder),
            programs: Vec::new(),
            last_request_id: REQUEST_ID_BASE,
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
    pub fn push_program(&mut self, coroutine: StylusCoroutine) -> u32 {
        self.programs.push(LaunchedProgram {
            coroutine,
            request: None,
            request_id: 0,
            response: None,
        });
        self.programs.len() as u32
    }

    pub fn pop_program(&mut self) {
        self.programs
            .pop()
            .expect("replay pops only programs it launched");
    }

    /// Enters the program `module` names, up to its first request, and names that request.
    pub fn start_program(&mut self, module: u32) -> u32 {
        assert_eq!(
            module,
            self.programs.len() as u32,
            "replay starts the program it launched last"
        );
        self.run_last_program(None)
    }

    /// Hands the program the response replay set for request `request_id` and runs it on to
    /// the next one, which the returned id names.
    pub fn answer_last_program(&mut self, request_id: u32) -> u32 {
        let response = self
            .program_awaiting(request_id)
            .response
            .take()
            .expect("replay sets a response before sending it");
        self.run_last_program(Some(response))
    }

    pub fn set_response(&mut self, request_id: u32, response: EvmResponse) {
        self.program_awaiting(request_id).response = Some(response);
    }

    /// What the last-launched program is waiting on, or the result it ended with.
    pub fn last_request(&self, request_id: u32) -> &EvmRequest {
        let program = self
            .programs
            .last()
            .expect("replay reads requests only while a program is launched");
        assert_eq!(request_id, program.request_id, "stale request id");
        program
            .request
            .as_ref()
            .expect("replay reads a request only after running the program")
    }

    /// Runs the last-launched program until it asks for something, and records what under a
    /// fresh id. A program that ends instead leaves the terminal request replay's loop reads
    /// as its result.
    fn run_last_program(&mut self, response: Option<EvmResponse>) -> u32 {
        self.last_request_id += 1;
        let request_id = self.last_request_id;
        let program = self
            .programs
            .last_mut()
            .expect("replay runs only programs it launched");
        let result = self
            .yielder
            .suspend(RunLastProgram {
                coroutine: &mut program.coroutine,
                response,
            })
            .expect("the event loop resumes replay with what the program did");

        program.request = Some(match result {
            ProgramResult::Yield(Suspend::EvmRequest(request)) => request,
            ProgramResult::Yield(Suspend::Unwind(_)) => {
                program.coroutine.done_request(UserOutcomeKind::Failure)
            }
            ProgramResult::Return(Ok(status)) => program.coroutine.done_request(match status {
                0 => UserOutcomeKind::Success,
                _ => UserOutcomeKind::Revert,
            }),
            ProgramResult::Return(Err(err)) => {
                unreachable!("a trapped program suspends rather than returning: {err}")
            }
        });
        program.request_id = request_id;
        request_id
    }

    /// The last-launched program, which is the one replay drives, having checked that
    /// `request_id` names the request it has pending.
    fn program_awaiting(&mut self, request_id: u32) -> &mut LaunchedProgram {
        let program = self
            .programs
            .last_mut()
            .expect("replay drives only programs it launched");
        assert_eq!(request_id, program.request_id, "stale request id");
        program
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
