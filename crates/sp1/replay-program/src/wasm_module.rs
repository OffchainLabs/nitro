// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use caller_env::{
    arbcrypto::host as arbcrypto, brotli::host as arbcompress, wasip1_stub::host as wasi,
    wavmio::host as wavmio,
};
use wasmer::{
    Engine, ExternType, Function, FunctionEnv, FunctionEnvMut, Imports, Instance, Module,
    RuntimeError, Store, imports, sys::NativeEngineExt,
};

use crate::{host_env::HostEnv, platform};

/// The instantiated replay.wasm, ready to run against the host API.
pub struct WasmModule {
    store: Store,
    instance: Instance,
}

impl WasmModule {
    /// Deserializes the AOT-compiled replay.wasm and instantiates it against the host API.
    pub fn instantiate(wasmu: &'static [u8]) -> Self {
        let mut store = Store::new(Engine::headless());
        let wasmu = bytes::Bytes::from_static(wasmu);
        let module = unsafe { Module::deserialize(&store, wasmu) }.expect("deserialize wasmu");
        let (imports, func_env) = build_imports(&mut store, &module);
        let instance = Instance::new(&mut store, &module, &imports).expect("instantiate wasmu");

        // Imports are built before the memory exists; backfill it from the instance's exports.
        let memory = instance
            .exports
            .get_memory("memory")
            .expect("exported memory");
        func_env.as_mut(&mut store).set_memory(memory.clone());

        Self { store, instance }
    }

    pub fn run(&mut self) {
        let start = self
            .instance
            .exports
            .get_function("_start")
            .expect("_start export");
        start.call(&mut self.store, &[]).expect("run replay.wasm");
    }
}

/// Builds the host API for replay.wasm. Not-yet-implemented imports get stubs that trap when
/// called, so instantiation succeeds and a run fails lazily, naming the first missing hostio.
fn build_imports(store: &mut Store, module: &Module) -> (Imports, FunctionEnv<HostEnv>) {
    let func_env = FunctionEnv::new(store, HostEnv::default());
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

    for import in module.imports() {
        if imports.exists(import.module(), import.name()) {
            continue;
        }
        let ExternType::Function(func_ty) = import.ty() else {
            panic!("unsupported non-function import: {import:?}");
        };
        let name = format!("{}::{}", import.module(), import.name());
        let stub = Function::new(store, func_ty, move |_args| {
            Err(RuntimeError::new(format!(
                "unexpected call to stub import {name}"
            )))
        });
        imports.define(import.module(), import.name(), stub);
    }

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
fn proc_exit(mut ctx: FunctionEnvMut<HostEnv>, code: u32) {
    if code == 0 {
        let (data, _) = ctx.data_and_store_mut();
        platform::print_string(
            1,
            format!(
                "Validation succeeds with hash 0x{}",
                hex::encode(data.input().large_globals[0])
            )
            .as_bytes(),
        );
    }
    platform::exit(code);
}
