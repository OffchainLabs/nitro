// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Replay.wasm hosted in its own coroutine: instantiation, host API, and exit policy.

use caller_env::{
    arbcrypto::host as arbcrypto, brotli::host as arbcompress,
    stylus_activation::host as activation, wasip1_stub::host as wasi, wavmio::host as wavmio,
};
use corosensei::{Coroutine, Yielder, stack::DefaultStack};
use wasmer::{
    Engine, Function, FunctionEnv, FunctionEnvMut, Imports, Instance, Module, Store, imports,
    sys::NativeEngineExt,
};

use crate::{
    STACK_SIZE,
    host_env::HostEnv,
    platform, programs,
    stylus::{EvmResponse, ProgramResult, StylusCoroutine},
};

pub struct RunLastProgram {
    pub coroutine: *mut StylusCoroutine,
    pub response: Option<EvmResponse>,
}

// SAFETY: not truly `Send` (it carries a pointer into replay's env), but it travels through a
// `Yielder` that wasmer's `FunctionEnv` payload requires to be. SP1 is single-threaded, so the
// claim is never exercised.
unsafe impl Send for RunLastProgram {}

/// Parks replay.wasm in a coroutine ready to run to completion when first resumed. It never
/// returns: the guest always halts inside a hostio (`proc_exit`, or the bootload sentinel
/// read), and a trap aborts without returning.
pub fn coroutine(wasmu: &'static [u8]) -> Coroutine<Option<ProgramResult>, RunLastProgram, ()> {
    Coroutine::with_stack(
        DefaultStack::new(STACK_SIZE).expect("create default stack"),
        move |yielder: &Yielder<Option<ProgramResult>, RunLastProgram>, _| {
            WasmModule::instantiate(wasmu, yielder).run();
        },
    )
}

/// The instantiated replay.wasm, ready to run against the host API.
struct WasmModule {
    store: Store,
    instance: Instance,
}

impl WasmModule {
    /// Deserializes the AOT-compiled replay.wasm and instantiates it against the host API.
    fn instantiate(
        wasmu: &'static [u8],
        yielder: &Yielder<Option<ProgramResult>, RunLastProgram>,
    ) -> Self {
        let mut store = Store::new(Engine::headless());
        let wasmu = bytes::Bytes::from_static(wasmu);
        let module = unsafe { Module::deserialize(&store, wasmu) }.expect("deserialize wasmu");
        let (imports, func_env) = build_imports(&mut store, yielder);
        let instance = Instance::new(&mut store, &module, &imports).expect("instantiate wasmu");

        // Imports are built before the memory exists; backfill it from the instance's exports.
        let memory = instance
            .exports
            .get_memory("memory")
            .expect("exported memory");
        func_env.as_mut(&mut store).set_memory(memory.clone());

        Self { store, instance }
    }

    fn run(&mut self) -> ! {
        let start = self
            .instance
            .exports
            .get_function("_start")
            .expect("_start export");
        let result = start.call(&mut self.store, &[]);
        unreachable!("replay.wasm returned instead of halting: {result:?}")
    }
}

/// Builds the host API for replay.wasm. Every import it declares is answered here, so an
/// unanswered one is an instantiation error rather than a trap at the call that needs it.
fn build_imports(
    store: &mut Store,
    yielder: &Yielder<Option<ProgramResult>, RunLastProgram>,
) -> (Imports, FunctionEnv<HostEnv>) {
    let func_env = FunctionEnv::new(store, HostEnv::new(yielder));
    macro_rules! func {
        ($func:expr) => {
            Function::new_typed_with_env(store, &func_env, $func)
        };
    }

    let mut imports = imports! {
        "arbcompress" => {
            "brotli_compress" => func!(arbcompress::brotli_compress::<HostEnv>),
            "brotli_decompress" => func!(arbcompress::brotli_decompress::<HostEnv>),
        },
        "arbcrypto" => {
            "ecrecovery" => func!(arbcrypto::ecrecovery::<HostEnv>),
            "keccak256" => func!(arbcrypto::keccak256::<HostEnv>),
        },
        "programs" => {
            "activate" => func!(activation::activate::<HostEnv>),
            "activate_v2" => func!(activation::activate_v2::<HostEnv>),
            "program_requires_prepare" => func!(programs::program_requires_prepare),
            "program_prepare" => func!(programs::program_prepare),
            "create_stylus_config" => func!(programs::create_stylus_config),
            "create_evm_data_v3" => func!(programs::create_evm_data_v3),
            "new_program" => func!(programs::new_program),
            "pop" => func!(programs::pop),
            "start_program" => func!(programs::start_program),
            "send_response" => func!(programs::send_response),
            "set_response" => func!(programs::set_response),
            "get_request" => func!(programs::get_request),
            "get_request_data" => func!(programs::get_request_data),
        },
        "hooks" => {
            "beforeFirstIO" => func!(dump_elf),
        },
        "wavmio" => {
            "getGlobalStateBytes32" => func!(wavmio::get_global_state_bytes32::<HostEnv>),
            "setGlobalStateBytes32" => func!(wavmio::set_global_state_bytes32::<HostEnv>),
            "getGlobalStateU64" => func!(wavmio::get_global_state_u64::<HostEnv>),
            "setGlobalStateU64" => func!(wavmio::set_global_state_u64::<HostEnv>),
            "readInboxMessage" => func!(wavmio::read_inbox_message::<HostEnv>),
            "readDelayedInboxMessage" => func!(wavmio::read_delayed_inbox_message::<HostEnv>),
            "resolvePreImage" => func!(wavmio::resolve_keccak_preimage::<HostEnv>),
            "resolveTypedPreimage" => func!(wavmio::resolve_typed_preimage::<HostEnv>),
            "validateCertificate" => func!(wavmio::validate_certificate::<HostEnv>),
        },
    };
    // `proc_exit` is runner policy (see below), so it is not part of the shared namespace.
    let mut wasi_ns = wasi::exports(store, &func_env);
    wasi_ns.insert("proc_exit", func!(proc_exit));
    imports.register_namespace("wasi_snapshot_preview1", wasi_ns);

    (imports, func_env)
}

/// Dumps the initialized guest as an ELF; replay.wasm calls this hook right before its first IO,
/// i.e. once all input-independent work is done. The dump must precede any input read: the input
/// region is excluded from the dump.
fn dump_elf(ctx: FunctionEnvMut<HostEnv>) {
    assert!(!ctx.data().input_initialized());
    platform::dump_elf();
}

/// The runner's exit policy: on success, print the validated end-state block hash — the line the
/// CI compares against JIT's — then halt with the guest's exit code either way.
fn proc_exit(ctx: FunctionEnvMut<HostEnv>, code: u32) {
    if code == 0 {
        platform::print_string(
            format!(
                "Validation succeeds with hash 0x{}",
                hex::encode(ctx.data().validation_input().large_globals[0])
            )
            .as_bytes(),
        );
    }
    platform::exit(code);
}
