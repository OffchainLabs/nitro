// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Hosting of the AOT-compiled replay.wasm inside the zkVM.

use caller_env::{GuestPtr, arbcrypto::host as arbcrypto, wasip1_stub::host as wasi};
use replay_io::recv::ValidationPayload;
use validation::ValidationInput;
use wasmer::{
    Engine, ExternType, Function, FunctionEnv, FunctionEnvMut, Imports, Instance, Module,
    RuntimeError, Store, imports, sys::NativeEngineExt,
};

use crate::state::CustomEnvData;

/// Deserializes the AOT-compiled replay.wasm and instantiates it against the host API.
pub fn instantiate(wasmu: &'static [u8]) -> (Store, Instance) {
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

    (store, instance)
}

pub fn run(store: &mut Store, instance: &Instance) {
    let start = instance
        .exports
        .get_function("_start")
        .expect("_start export");
    start.call(store, &[]).expect("run replay.wasm");
}

/// Builds the host API for replay.wasm: real wasi and arbcrypto imports; everything else
/// (including `proc_exit`, which is runner policy) is a stub import that traps when called.
fn build_imports(store: &mut Store, module: &Module) -> (Imports, FunctionEnv<CustomEnvData>) {
    let func_env = FunctionEnv::new(store, CustomEnvData::default());
    macro_rules! func {
        ($func:expr) => {
            Function::new_typed_with_env(store, &func_env, $func)
        };
    }

    let mut imports = imports! {
        "arbcrypto" => {
            "ecrecovery" => func!(arbcrypto::ecrecovery::<CustomEnvData>),
            "keccak256" => func!(arbcrypto::keccak256::<CustomEnvData>),
        },
        "hooks" => {
            "beforeFirstIO" => func!(dump_elf),
        },
        "wavmio" => {
            "getGlobalStateBytes32" => func!(get_global_state_bytes32),
        },
    };
    imports.register_namespace("wasi_snapshot_preview1", wasi::exports(store, &func_env));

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
/// i.e. once all input-independent work is done.
fn dump_elf(_ctx: FunctionEnvMut<CustomEnvData>) {
    sp1_zkvm::syscalls::syscall_dump_elf();
}

/// Temporary stand-in for the first wavmio read: consumes the validation payload and halts.
/// Bootload ends here by design; validation is still mocked.
fn get_global_state_bytes32(_ctx: FunctionEnvMut<CustomEnvData>, _idx: u32, _out_ptr: GuestPtr) {
    match replay_io::recv::validation_payload() {
        ValidationPayload::Bootload => sp1_zkvm::syscalls::syscall_halt(0),
        ValidationPayload::Input(payload) => {
            let input = ValidationInput::from_bytes(payload).expect("parse validation input");
            println!(
                "Validation MOCKED with hash 0x{}",
                hex::encode(input.large_globals[0])
            );
            sp1_zkvm::syscalls::syscall_halt(0);
        }
    }
}
