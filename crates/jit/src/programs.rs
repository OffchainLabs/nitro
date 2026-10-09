// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The replay store's `programs` namespace — the main-thread side of the
//! bridge.
//!
//! Everything here is built into the **replay store**; its counterpart on the
//! other side is [`crate::stylus_host::hostios`]. `replay.wasm` imports
//! `programs.*` to drive Stylus, and this module answers those imports out of
//! the machine's own `user_host.wasm`, `program_exec.wasm` and `forward.wasm`:
//!
//! - `start_program` and `send_response` bind straight to `program_exec.wasm`, instantiated in the
//!   replay store, because they must return to Go while the program stays parked on the other
//!   stack;
//! - everything else becomes a trampoline across the bridge onto the Stylus host store.
//!
//! The trampolines are generated from `replay.wasm`'s own import signatures
//! rather than a hardcoded list, so a machine that adds or drops a `programs`
//! entry point needs no change here. Four are explicit instead:
//!
//! - `create_stylus_config` and `activate_v2` carry the chain's Stylus version, which jit reads
//!   on the way past to start the Stylus host store with ([`record_stylus_version`]);
//! - `program_requires_prepare` and `program_prepare` exist for the validation environment to
//!   answer, and are answered here as the proof machine's `user_host.wasm` answers them
//!   (`crates/wasm-libraries/user-host/src/link.rs`): nothing requires preparing.

use std::{collections::HashMap, sync::Arc};

use eyre::{Result, bail};
use wasmer::{
    AsStoreRef, Exports, Function, FunctionEnv, FunctionEnvMut, Imports, Module, RuntimeError,
    Store, Value,
};

use crate::{
    bridge::{Outcome, StylusHostBridge},
    link::{CompiledLibraries, Linker},
    machine::WasmEnv,
    stylus_host::build_store,
};

/// Builds the `programs` namespace backed by the loaded modules, from the
/// imports `replay` declares.
pub(crate) fn programs_namespace(
    store: &mut Store,
    env: &FunctionEnv<WasmEnv>,
    replay: &Module,
    program_exec: wasmer::Instance,
) -> Result<Exports> {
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

        let func = match name.as_str() {
            "create_stylus_config" => {
                Function::new_typed_with_env(store, env, create_stylus_config)
            }
            "activate_v2" => Function::new_typed_with_env(store, env, activate_v2),
            "program_requires_prepare" => {
                Function::new_typed_with_env(store, env, program_requires_prepare)
            }
            "program_prepare" => Function::new_typed_with_env(store, env, program_prepare),
            _ => {
                let Some(ty) = import.ty().func() else {
                    bail!("programs.{name} is not a function import");
                };
                let export = format!("programs__{name}");
                Function::new_with_env(store, env, ty.clone(), move |mut env, args| {
                    rpc(&mut env, &export, args.to_vec())
                })
            }
        };
        ns.insert(name, func);
    }
    Ok(ns)
}

/// `programs.create_stylus_config`, with the version it carries captured.
///
/// The signature is `arbos/programs/wasm_api.go`'s import. A machine whose
/// import disagrees fails to instantiate rather than binding a wrong function.
fn create_stylus_config(
    mut env: FunctionEnvMut<WasmEnv>,
    version: u32,
    max_depth: u32,
    ink_price: u32,
    debug: u32,
) -> Result<u64, RuntimeError> {
    record_stylus_version(&mut env, version)?;
    let args = vec![
        version.into(),
        max_depth.into(),
        ink_price.into(),
        debug.into(),
    ];
    match rpc(&mut env, "programs__create_stylus_config", args)?.as_slice() {
        [Value::I64(config)] => Ok(*config as u64),
        other => Err(RuntimeError::new(format!(
            "create_stylus_config returned {other:?}"
        ))),
    }
}

/// `programs.activate_v2`, with the version it carries captured.
///
/// The signature is `arbos/programs/wasm.go`'s import; see
/// [`create_stylus_config`] for why it is spelled out.
#[allow(clippy::too_many_arguments)]
fn activate_v2(
    mut env: FunctionEnvMut<WasmEnv>,
    wasm_ptr: u32,
    wasm_size: u32,
    pages_ptr: u32,
    asm_estimate_ptr: u32,
    init_cost_ptr: u32,
    cached_init_cost_ptr: u32,
    stylus_version: u32,
    arbos_version: u64,
    debug: u32,
    codehash: u32,
    module_hash_ptr: u32,
    gas_ptr: u32,
    err_buf: u32,
    err_buf_len: u32,
) -> Result<u32, RuntimeError> {
    record_stylus_version(&mut env, stylus_version)?;
    let args = vec![
        wasm_ptr.into(),
        wasm_size.into(),
        pages_ptr.into(),
        asm_estimate_ptr.into(),
        init_cost_ptr.into(),
        cached_init_cost_ptr.into(),
        stylus_version.into(),
        arbos_version.into(),
        debug.into(),
        codehash.into(),
        module_hash_ptr.into(),
        gas_ptr.into(),
        err_buf.into(),
        err_buf_len.into(),
    ];
    match rpc(&mut env, "programs__activate_v2", args)?.as_slice() {
        [Value::I32(err_len)] => Ok(*err_len as u32),
        other => Err(RuntimeError::new(format!("activate_v2 returned {other:?}"))),
    }
}

/// `programs.program_requires_prepare`: nothing does.
///
/// Preparation is the validation environment's hook, answered without crossing
/// the bridge. The proof machine's `user_host.wasm` answers 0 too, so a program
/// is never prepared under either validator.
fn program_requires_prepare(_env: FunctionEnvMut<WasmEnv>, _module_hash_ptr: u32) -> u32 {
    0
}

/// `programs.program_prepare`: a no-op, as in the proof machine's
/// `user_host.wasm`. Unreachable while [`program_requires_prepare`] answers 0,
/// and bound explicitly so that a machine importing it never crosses the
/// bridge for it.
#[allow(clippy::too_many_arguments)]
fn program_prepare(
    _env: FunctionEnvMut<WasmEnv>,
    _wasm_ptr: u32,
    _wasm_size: u64,
    _module_hash_ptr: u32,
    _codehash_ptr: u32,
    _max_wasm_size: u32,
    _page_limit: u32,
    _debug: u32,
    _stylus_version: u32,
) {
}

/// Pins this validation's Stylus version from a `programs` call that carries
/// it.
///
/// The first call starts the Stylus host store with it, where wasmer reads it
/// for `memory.fill` semantics and table limits. Every later call should agree,
/// as one validation is one block; one that does not is logged and the first
/// version kept.
fn record_stylus_version(
    env: &mut FunctionEnvMut<WasmEnv>,
    version: u32,
) -> Result<(), RuntimeError> {
    let Ok(version) = u16::try_from(version) else {
        return Err(RuntimeError::new(format!(
            "stylus version {version} does not fit in a u16"
        )));
    };
    match env.data().stylus_version {
        None => {
            start_bridge(env, version).map_err(runtime_error)?;
            env.data_mut().stylus_version = Some(version);
        }
        Some(first) if first != version => eprintln!(
            "JIT: stylus version {version} differs from this validation's {first}; keeping {first}"
        ),
        Some(_) => {}
    }
    Ok(())
}

/// Instantiates `program_exec.wasm` in the replay store.
///
/// It belongs in this store rather than the Stylus host store because its
/// frames must sit on the main stack: `programs__send_response` calls
/// `program_continue` and then inspects what came back, so it has to be a fresh
/// call on this side while the program it resumes stays parked on the other.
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
/// Both hand back a bare `u32`; it is program_exec's own `check_program_done`
/// that decides whether the value is a request id or a terminal status.
fn program_exec_hostios(store: &mut Store, env: &FunctionEnv<WasmEnv>) -> Exports {
    let mut ns = Exports::new();
    ns.insert(
        "program_call_main",
        Function::new_typed_with_env(
            store,
            env,
            |mut env: FunctionEnvMut<WasmEnv>, module: u32, args_len: u32| {
                switch(&mut env, |bridge| bridge.enter_program(module, args_len))
            },
        ),
    );
    ns.insert(
        "program_continue",
        Function::new_typed_with_env(store, env, |mut env: FunctionEnvMut<WasmEnv>, id: u32| {
            switch(&mut env, |bridge| bridge.resume(id))
        }),
    );
    ns
}

fn switch(
    env: &mut FunctionEnvMut<WasmEnv>,
    act: impl FnOnce(&StylusHostBridge) -> Result<Outcome>,
) -> Result<u32, RuntimeError> {
    let bridge = bridge(env).map_err(runtime_error)?;
    match act(&bridge).map_err(runtime_error)? {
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
    let bridge = bridge(env).map_err(runtime_error)?;
    let Some(memory) = env.data().memory.clone() else {
        return Err(RuntimeError::new("replay's memory is not registered yet"));
    };

    // SAFETY: the memory is this thread's, and this thread blocks for the
    // whole crossing. Only an immutable borrow of the store is held across it,
    // so nothing aliases the memory the cothread is about to touch.
    unsafe { bridge.call_lending_memory(&memory, &env.as_store_ref(), export, args) }
        .map_err(runtime_error)
}

/// The bridge to the Stylus host store, which [`start_bridge`] must have
/// started.
///
/// Every `programs` call that crosses the bridge is preceded, in the Go
/// side's order, by one that carries the Stylus version and so starts it; the
/// two that are not, `program_requires_prepare` and `program_prepare`, are
/// answered without crossing. Reaching here with no bridge means a machine
/// whose order differs, or a version-carrying entry point this file does not
/// know, and either must fail the validation rather than run programs at a
/// default version.
fn bridge(env: &mut FunctionEnvMut<WasmEnv>) -> Result<Arc<StylusHostBridge>> {
    match &env.data().bridge {
        Some(bridge) => Ok(bridge.clone()),
        None => bail!(
            "the Stylus host was reached before a call carrying the Stylus version started it"
        ),
    }
}

/// Starts the Stylus host store on its cothread, built at `stylus_version`.
///
/// Started on first use rather than at load, for the fork: `WasmEnv::acquire_input`
/// forks on the first wavmio call, and a cothread spawned before it would not
/// survive into the child. The library modules must be *compiled* before that
/// same fork — see [`CompiledLibraries`]. Compile early, instantiate late.
pub(crate) fn start_bridge(
    env: &mut FunctionEnvMut<WasmEnv>,
    stylus_version: u16,
) -> Result<Arc<StylusHostBridge>> {
    if env.data().bridge.is_some() {
        bail!("the Stylus host was started twice");
    }

    let (libraries, asms, go_state) = {
        let data = env.data();
        let Some(libraries) = data.libraries.clone() else {
            bail!("the loaded Stylus host was requested before its modules were compiled");
        };
        let asms: HashMap<_, _> = data
            .module_asms
            .iter()
            .map(|(hash, asm)| (*hash, asm.to_vec()))
            .collect();
        (libraries, asms, data.go_state.clone())
    };

    let bridge = Arc::new(build_store(&libraries, asms, go_state, stylus_version)?.spawn()?);
    env.data_mut().bridge = Some(bridge.clone());
    Ok(bridge)
}

fn runtime_error(error: eyre::Report) -> RuntimeError {
    RuntimeError::new(error.to_string())
}
