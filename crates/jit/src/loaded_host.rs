// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Wiring `replay.wasm`'s `programs` namespace to the loaded library modules.
//!
//! With `--machine-dir`, jit stops implementing the Stylus host and starts
//! running the machine's own `user_host.wasm`, `program_exec.wasm` and
//! `forward.wasm`. This module builds the namespace that makes that swap:
//!
//! - `start_program` and `send_response` bind straight to `program_exec.wasm`, instantiated in this
//!   store, because they must return to Go while the program stays parked on the other stack;
//! - everything else becomes a trampoline onto the cothread.
//!
//! The trampolines are generated from `replay.wasm`'s own import signatures
//! rather than a hardcoded list, so a machine that adds or drops a `programs`
//! entry point needs no change here — which is the same version-independence
//! that motivates loading the modules at all.

use std::{collections::HashMap, sync::Arc};

use eyre::{Result, bail};
use wasmer::{
    Exports, Function, FunctionEnv, FunctionEnvMut, Imports, Module, RuntimeError, Store, Value,
};

use crate::{
    cothread::{Outcome, StylusHostCothread},
    link::{CompiledLibraries, Linker, instantiate_libraries},
    machine::WasmEnv,
    wavm_env::RawWindow,
};

/// Builds the `programs` namespace backed by the loaded modules.
///
/// `replay` is the module about to be instantiated; its imports drive what
/// gets generated.
pub fn programs_namespace(
    store: &mut Store,
    env: &FunctionEnv<WasmEnv>,
    replay: &Module,
    libraries: &CompiledLibraries,
) -> Result<Exports> {
    let program_exec = instantiate_program_exec(store, env, libraries)?;

    let mut ns = Exports::new();
    for import in replay.imports() {
        if import.module() != "programs" {
            continue;
        }
        let name = import.name().to_owned();

        // program_exec owns the Go-facing call protocol: which of a request id
        // and a terminal status came back, and what to do about it. Binding
        // its exports directly is what keeps that decision out of jit.
        if let Ok(func) = program_exec
            .exports
            .get_function(&format!("programs__{name}"))
        {
            ns.insert(name, func.clone());
            continue;
        }

        let Some(ty) = import.ty().func() else {
            bail!("programs.{name} is not a function import");
        };
        let export = format!("programs__{name}");
        ns.insert(
            name,
            Function::new_with_env(store, env, ty.clone(), move |mut env, args| {
                rpc(&mut env, &export, args.to_vec())
            }),
        );
    }
    Ok(ns)
}

/// Instantiates `program_exec.wasm` in this store.
///
/// It belongs here rather than with the cothread because its frames must sit
/// on the main stack: `programs__send_response` calls `program_continue` and
/// then inspects what came back, so it has to be a fresh call on this side
/// while the program it resumes stays parked on the other.
pub(crate) fn instantiate_program_exec(
    store: &mut Store,
    env: &FunctionEnv<WasmEnv>,
    libraries: &CompiledLibraries,
) -> Result<wasmer::Instance> {
    let module = libraries.program_exec();
    let mut host = Imports::new();

    // program_exec's two user_host imports are ordinary crossings...
    for name in ["args_len", "set_done"] {
        let Some(ty) = module
            .imports()
            .find(|i| i.module() == "program_internal" && i.name() == name)
            .and_then(|i| i.ty().func().cloned())
        else {
            bail!("program_exec.wasm does not import program_internal.{name}");
        };
        let export = format!("program_internal__{name}");
        host.define(
            "program_internal",
            name,
            Function::new_with_env(store, env, ty, move |mut env, args| {
                rpc(&mut env, &export, args.to_vec())
            }),
        );
    }

    // ...and its two thread-switching imports drive the cothread.
    host.register_namespace("hostio", program_exec_hostios(store, env));

    Linker::new().instantiate(store, module, &host)
}

/// The `hostio` namespace as `program_exec.wasm` imports it.
///
/// The complement of [`crate::wavm_env::user_host_hostios`]: `hostio` has two
/// importers and they sit in different stores, so each store defines only what
/// the module in it actually asks for. Both of these hand back a bare `u32`; it
/// is program_exec's own `check_program_done` that decides whether the value is
/// a request id or a terminal status, which is precisely the protocol logic
/// jit no longer owns.
pub fn program_exec_hostios(store: &mut Store, env: &FunctionEnv<WasmEnv>) -> Exports {
    let mut ns = Exports::new();
    ns.insert(
        "program_call_main",
        Function::new_typed_with_env(
            store,
            env,
            |mut env: FunctionEnvMut<WasmEnv>, module: u32, args_len: u32| {
                switch(&mut env, |cothread| {
                    cothread.enter_program(module, args_len)
                })
            },
        ),
    );
    ns.insert(
        "program_continue",
        Function::new_typed_with_env(store, env, |mut env: FunctionEnvMut<WasmEnv>, id: u32| {
            switch(&mut env, |cothread| cothread.resume(id))
        }),
    );
    ns
}

fn switch(
    env: &mut FunctionEnvMut<WasmEnv>,
    act: impl FnOnce(&StylusHostCothread) -> Result<Outcome>,
) -> Result<u32, RuntimeError> {
    let cothread = cothread(env).map_err(runtime_error)?;
    match act(&cothread).map_err(runtime_error)? {
        Outcome::Parked(id) => Ok(id),
        Outcome::Finished(status) => Ok(status),
    }
}

/// Runs a `user_host` export on the cothread, giving it a window onto this
/// thread's memory for the duration.
fn rpc(
    env: &mut FunctionEnvMut<WasmEnv>,
    export: &str,
    args: Vec<Value>,
) -> Result<Vec<Value>, RuntimeError> {
    let cothread = cothread(env).map_err(runtime_error)?;

    let window = {
        let (data, store) = env.data_and_store_mut();
        let Some(memory) = data.memory.clone() else {
            return Err(RuntimeError::new("replay's memory is not registered yet"));
        };
        // SAFETY: this thread blocks inside `call` below for the whole
        // crossing, so the window cannot be invalidated while in use.
        unsafe { RawWindow::capture(&memory, &store) }
    };

    // SAFETY: as above. The borrows are released before the call so nothing
    // aliases the memory the cothread is about to touch.
    unsafe { cothread.call_user_host(export, args, window) }.map_err(runtime_error)
}

/// The cothread, started on first use.
///
/// Deliberately lazy, for the fork. `WasmEnv::acquire_input` forks on the first
/// wavmio call and documents that the process is single-threaded there, so a
/// cothread spawned earlier would not survive into the child. Note the
/// complement: the library modules must be *compiled* before that same fork,
/// because wasmer compiles through rayon and the child inherits none of its
/// worker threads — see [`CompiledLibraries`]. Compile early, instantiate
/// late.
fn cothread(env: &mut FunctionEnvMut<WasmEnv>) -> Result<Arc<StylusHostCothread>> {
    if let Some(cothread) = &env.data().cothread {
        return Ok(cothread.clone());
    }

    let (libraries, asms, go_state, engine) = {
        let data = env.data();
        let Some(libraries) = data.libraries.clone() else {
            bail!("the loaded Stylus host was requested before its modules were compiled");
        };
        let asms: HashMap<_, _> = data
            .module_asms
            .iter()
            .map(|(hash, asm)| (*hash, asm.to_vec()))
            .collect();
        (
            libraries,
            asms,
            data.go_state.clone(),
            data.stylus_engine()?,
        )
    };

    let (store, wavm_env, _) = instantiate_libraries(&libraries, engine, asms, go_state)?;
    let cothread = Arc::new(StylusHostCothread::spawn(store, wavm_env)?);
    env.data_mut().cothread = Some(cothread.clone());
    Ok(cothread)
}

fn runtime_error(error: eyre::Report) -> RuntimeError {
    RuntimeError::new(error.to_string())
}
