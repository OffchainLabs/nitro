// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The import tables the Stylus host store's modules reach for.
//!
//! Three kinds of module live in that store and each asks for a different set:
//!
//! - `user_host.wasm` imports [`env_hostios`] (the four caller-relative memory
//!   accessors) and [`user_host_hostios`] (linking, parking and metering);
//! - a linked Stylus program imports the `vm_hooks` its wasm declares, wrapped
//!   by `vm_hook_trampoline`, plus `console_hostios` when built for debug;
//! - `forward.wasm` imports nothing from the host — it is satisfied entirely by
//!   `user_host`'s exports through [`crate::link::Linker`].
//!
//! [`crate::stylus_host::build_store`] assembles the first two; the third is
//! built per program by `wavm_link_module` as programs are linked.

use arbutil::Bytes32;
use eyre::{Result, bail};
use prover::programs::{
    depth::STYLUS_STACK_LEFT,
    meter::{STYLUS_INK_LEFT, STYLUS_INK_STATUS},
};
use wasmer::{
    AsStoreMut, Exports, Extern, Function, FunctionEnv, FunctionEnvMut, Instance, Module,
    RuntimeError, StoreMut, Value,
};

use super::{CallerModule, LinkedProgram, StylusHostEnv, with_caller};

/// Reads `len` bytes at `ptr` from the caller's memory, bounds-checked.
fn read(
    env: &mut FunctionEnvMut<StylusHostEnv>,
    ptr: u32,
    buf: &mut [u8],
) -> Result<(), RuntimeError> {
    let (data, store) = env.data_and_store_mut();
    if let Some(window) = data.parked_caller() {
        return window.read(ptr, buf).map_err(err);
    }
    let memory = data.caller_memory().map_err(err)?.expect("checked above");
    memory
        .view(&store)
        .read(ptr.into(), buf)
        .map_err(|e| RuntimeError::new(format!("wavm_caller read at {ptr}: {e}")))
}

/// Writes `buf` at `ptr` into the caller's memory, bounds-checked.
fn write(
    env: &mut FunctionEnvMut<StylusHostEnv>,
    ptr: u32,
    buf: &[u8],
) -> Result<(), RuntimeError> {
    let (data, store) = env.data_and_store_mut();
    if let Some(window) = data.parked_caller() {
        return window.write(ptr, buf).map_err(err);
    }
    let memory = data.caller_memory().map_err(err)?.expect("checked above");
    memory
        .view(&store)
        .write(ptr.into(), buf)
        .map_err(|e| RuntimeError::new(format!("wavm_caller write at {ptr}: {e}")))
}

fn err(e: eyre::Report) -> RuntimeError {
    RuntimeError::new(e.to_string())
}

fn caller_load8(mut env: FunctionEnvMut<StylusHostEnv>, ptr: u32) -> Result<u32, RuntimeError> {
    let mut buf = [0u8; 1];
    read(&mut env, ptr, &mut buf)?;
    Ok(buf[0].into())
}

fn caller_load32(mut env: FunctionEnvMut<StylusHostEnv>, ptr: u32) -> Result<u32, RuntimeError> {
    let mut buf = [0u8; 4];
    read(&mut env, ptr, &mut buf)?;
    Ok(u32::from_le_bytes(buf))
}

fn caller_store8(
    mut env: FunctionEnvMut<StylusHostEnv>,
    ptr: u32,
    value: u32,
) -> Result<(), RuntimeError> {
    write(&mut env, ptr, &[value as u8])
}

fn caller_store32(
    mut env: FunctionEnvMut<StylusHostEnv>,
    ptr: u32,
    value: u32,
) -> Result<(), RuntimeError> {
    write(&mut env, ptr, &value.to_le_bytes())
}

/// Reads a global off a linked program, by the name the Stylus middleware
/// gives it.
fn get_global<T>(env: &mut FunctionEnvMut<StylusHostEnv>, index: usize, name: &str) -> Result<T>
where
    T: TryFrom<Value>,
    T::Error: std::fmt::Debug,
{
    let (data, mut store) = env.data_and_store_mut();
    let global = data.program(index)?.instance.exports.get_global(name)?;
    let value = global.get(&mut store);
    T::try_from(value).map_err(|e| eyre::eyre!("global {name} has unexpected type: {e:?}"))
}

fn set_global(
    env: &mut FunctionEnvMut<StylusHostEnv>,
    index: usize,
    name: &str,
    value: impl Into<Value>,
) -> Result<()> {
    let (data, mut store) = env.data_and_store_mut();
    let global = data.program(index)?.instance.exports.get_global(name)?;
    Ok(global.set(&mut store, value.into())?)
}

/// Resolves the module index for the caller-relative metering hostios.
fn caller_index(env: &FunctionEnvMut<StylusHostEnv>) -> Result<usize> {
    match env.data().caller()? {
        CallerModule::Program(index) => Ok(*index),
        // Only a Stylus program carries the middleware's globals; the module
        // driving the `programs__*` entry points is not metered.
        CallerModule::Host(_) | CallerModule::Parked(_) => {
            bail!("caller-relative metering hostio invoked outside a program")
        }
    }
}

/// `wavm_link_module` — instantiate an activated program and return its module
/// index.
///
/// The hash is read from **user_host's own** memory rather than the caller's:
/// user_host stages it through a local, 256-byte-aligned `MemoryLeaf` before
/// calling (see `crates/wasm-libraries/user-host/src/link.rs`).
fn link_module(mut env: FunctionEnvMut<StylusHostEnv>, hash_ptr: u32) -> Result<u32, RuntimeError> {
    let link = |env: &mut FunctionEnvMut<StylusHostEnv>| -> Result<u32> {
        let mut hash = [0u8; 32];
        {
            let (data, store) = env.data_and_store_mut();
            let Some(memory) = data.user_host_memory.clone() else {
                bail!("wavm_link_module before user_host's memory was registered");
            };
            memory.view(&store).read(hash_ptr.into(), &mut hash)?;
        }
        let hash = Bytes32(hash);

        let env_handle = env.as_ref();
        let (data, mut store) = env.data_and_store_mut();
        let Some(engine) = data.stylus_engine.clone() else {
            bail!("wavm_link_module before the Stylus engine was registered");
        };
        let Some(asm) = data.module_asms.get(&hash).cloned() else {
            bail!("no activated program for module hash {hash}");
        };

        // Deserialized by the Stylus engine that produced it, then instantiated
        // into this store. Instantiation does not recompile, so the store's
        // plain engine never re-instruments the program.
        let module = unsafe { Module::deserialize_unchecked(&engine, asm)? };

        // The index this program is about to be given by the push below. The
        // trampolines capture it, and stay correct across link/unlink because
        // each one lives and dies with the instance it was built for.
        let program = data.programs.len() + 1;

        // The program's `vm_hooks` are satisfied by `forward.wasm`, which is
        // what routes them into the loaded `user_host.wasm` — wrapped so the
        // crossing names this program as the caller.
        let mut imports = wasmer::Imports::new();
        imports.register_namespace(
            "console",
            console_hostios(&mut store.as_store_mut(), &env_handle, program),
        );
        for import in module.imports() {
            let (ns, name) = (import.module(), import.name());
            if imports.get_export(ns, name).is_some() {
                continue; // already provided, e.g. the debug `console` namespace
            }
            let Some(Extern::Function(target)) = data.vm_hooks.get(&format!("{ns}__{name}")) else {
                bail!("user program imports unsatisfied symbol {ns}.{name}");
            };
            let trampoline =
                vm_hook_trampoline(&mut store.as_store_mut(), &env_handle, target, program);
            imports.define(ns, name, trampoline);
        }
        let instance = Instance::new(&mut store.as_store_mut(), &module, &imports)?;
        let memory = instance.exports.get_memory("memory")?.clone();

        let data = env.data_mut();
        data.programs.push(LinkedProgram { instance, memory });
        Ok(data.programs.len() as u32)
    };
    link(&mut env).map_err(err)
}

fn unlink_module(mut env: FunctionEnvMut<StylusHostEnv>) {
    env.data_mut().programs.pop();
}

/// The `hostio` namespace as `user_host.wasm` imports it.
///
/// `program_exec.wasm` imports a different pair from the same namespace —
/// `program_call_main` and `program_continue` — but it is instantiated in the
/// main thread's store, so those are built there instead by
/// `crate::programs::program_exec_hostios`. Defining them here as well
/// would leave this store offering functions nothing in it imports, and would
/// turn a program_exec instantiated on the wrong side into a runtime error
/// rather than an unresolved import.
pub(crate) fn user_host_hostios(store: &mut StoreMut, env: &FunctionEnv<StylusHostEnv>) -> Exports {
    let mut ns = Exports::new();
    macro_rules! func {
        ($name:expr, $f:expr) => {
            ns.insert($name, Function::new_typed_with_env(store, env, $f));
        };
    }

    func!("wavm_link_module", link_module);
    func!("wavm_unlink_module", unlink_module);

    // Parks the running program and hands control back to the main thread.
    // Without a cothread there is no second stack to park on, and
    // `StylusHostEnv::channels` says so rather than deadlocking.
    func!("program_request", |mut env: FunctionEnvMut<
        StylusHostEnv,
    >,
                              id: u32|
     -> Result<u32, RuntimeError> {
        super::StylusHostStore::park(&mut env, id).map_err(err)
    });

    // Explicit-index forms, used from the `programs__*` direction.
    func!("program_ink_left", |mut env: FunctionEnvMut<
        StylusHostEnv,
    >,
                               module: u32|
     -> Result<u64, RuntimeError> {
        get_global(&mut env, module as usize, STYLUS_INK_LEFT).map_err(err)
    });
    func!("program_ink_status", |mut env: FunctionEnvMut<
        StylusHostEnv,
    >,
                                 module: u32|
     -> Result<u32, RuntimeError> {
        get_global(&mut env, module as usize, STYLUS_INK_STATUS).map_err(err)
    });
    func!("program_set_ink", |mut env: FunctionEnvMut<
        StylusHostEnv,
    >,
                              module: u32,
                              ink: u64|
     -> Result<(), RuntimeError> {
        set_global(&mut env, module as usize, STYLUS_INK_LEFT, ink).map_err(err)?;
        set_global(&mut env, module as usize, STYLUS_INK_STATUS, 0u32).map_err(err)
    });
    func!("program_stack_left", |mut env: FunctionEnvMut<
        StylusHostEnv,
    >,
                                 module: u32|
     -> Result<u32, RuntimeError> {
        get_global(&mut env, module as usize, STYLUS_STACK_LEFT).map_err(err)
    });
    func!("program_set_stack", |mut env: FunctionEnvMut<
        StylusHostEnv,
    >,
                                module: u32,
                                stack: u32|
     -> Result<(), RuntimeError> {
        set_global(&mut env, module as usize, STYLUS_STACK_LEFT, stack).map_err(err)
    });
    func!("program_memory_size", |mut env: FunctionEnvMut<
        StylusHostEnv,
    >,
                                  module: u32|
     -> Result<u32, RuntimeError> {
        let (data, store) = env.data_and_store_mut();
        let memory = &data.program(module as usize).map_err(err)?.memory;
        Ok(memory.view(&store).size().0)
    });

    // CallerModule-relative forms, used when user_host is reached through `forward`
    // and the running program is implicit.
    func!(
        "user_ink_left",
        |mut env: FunctionEnvMut<StylusHostEnv>| -> Result<u64, RuntimeError> {
            let index = caller_index(&env).map_err(err)?;
            get_global(&mut env, index, STYLUS_INK_LEFT).map_err(err)
        }
    );
    func!("user_ink_status", |mut env: FunctionEnvMut<
        StylusHostEnv,
    >|
     -> Result<u32, RuntimeError> {
        let index = caller_index(&env).map_err(err)?;
        get_global(&mut env, index, STYLUS_INK_STATUS).map_err(err)
    });
    func!("user_set_ink", |mut env: FunctionEnvMut<StylusHostEnv>,
                           ink: u64,
                           status: u32|
     -> Result<(), RuntimeError> {
        let index = caller_index(&env).map_err(err)?;
        set_global(&mut env, index, STYLUS_INK_LEFT, ink).map_err(err)?;
        set_global(&mut env, index, STYLUS_INK_STATUS, status).map_err(err)
    });
    ns
}

/// Wraps one of `forward.wasm`'s `vm_hooks__*` exports so that the program
/// calling it is the caller for the duration.
///
/// This is the program side of the boundary. Its counterpart is
/// [`super::call_user_host`], which does the same for the host side; between them,
/// whoever crosses into user_host names the caller for that crossing and no
/// ambient caller spans a program's execution.
///
/// `forward.wasm` is wrapped rather than replaced. Past its wrappers it holds
/// the trap flag that `user_host` sets on any hostio error, and the `$check`
/// that turns the flag into a trap in the program's own frame — the thing that
/// decides when a Stylus program fails. Synthesizing that here would put
/// consensus-visible control flow back into jit.
///
/// The signature comes from forward's own export, so nothing here hardcodes
/// the hostio list.
fn vm_hook_trampoline(
    store: &mut StoreMut,
    env: &FunctionEnv<StylusHostEnv>,
    target: &Function,
    program: usize,
) -> Function {
    let ty = target.ty(store);
    let target = target.clone();
    Function::new_with_env(store, env, ty, move |mut env, args| {
        let handle = env.as_ref();
        let target = target.clone();
        let values = with_caller(&mut env, &handle, CallerModule::Program(program), |store| {
            target.call(store, args)
        })?;
        Ok(values.into())
    })
}

/// The `console` namespace a debug-built Stylus program imports.
///
/// The proof machine treats these as debug hostios outside consensus: the
/// logging ones have empty bodies and the tee ones return their argument
/// (`prover::host::Hostio::body`). jit additionally prints, which is the whole
/// point of them for a Stylus developer and changes no state.
fn console_hostios(
    store: &mut StoreMut,
    env: &FunctionEnv<StylusHostEnv>,
    program: usize,
) -> Exports {
    let mut ns = Exports::new();
    macro_rules! log {
        ($name:expr, $ty:ty) => {
            ns.insert(
                $name,
                Function::new_typed(store, |value: $ty| println!("Stylus says: {value}")),
            );
        };
    }
    macro_rules! tee {
        ($name:expr, $ty:ty) => {
            ns.insert(
                $name,
                Function::new_typed(store, |value: $ty| -> $ty {
                    println!("Stylus says: {value}");
                    value
                }),
            );
        };
    }
    log!("log_i32", u32);
    log!("log_i64", u64);
    log!("log_f32", f32);
    log!("log_f64", f64);
    tee!("tee_i32", u32);
    tee!("tee_i64", u64);
    tee!("tee_f32", f32);
    tee!("tee_f64", f64);

    // The text lives in the calling program's memory, so this sets the caller
    // for itself the way a vm_hook trampoline does — it is the other door from
    // a program into caller-relative code.
    ns.insert(
        "log_txt",
        Function::new_typed_with_env(
            store,
            env,
            move |mut env: FunctionEnvMut<StylusHostEnv>,
                  ptr: u32,
                  len: u32|
                  -> Result<(), RuntimeError> {
                let handle = env.as_ref();
                let mut text = vec![0u8; len as usize];
                with_caller(&mut env, &handle, CallerModule::Program(program), |env| {
                    read(env, ptr, &mut text)
                })?;
                println!("Stylus says: {}", String::from_utf8_lossy(&text));
                Ok(())
            },
        ),
    );
    ns
}

/// The `env` namespace that `user_host.wasm` imports.
pub(super) fn env_hostios(store: &mut StoreMut, env: &FunctionEnv<StylusHostEnv>) -> Exports {
    let mut ns = Exports::new();
    ns.insert(
        "wavm_caller_load8",
        Function::new_typed_with_env(store, env, caller_load8),
    );
    ns.insert(
        "wavm_caller_load32",
        Function::new_typed_with_env(store, env, caller_load32),
    );
    ns.insert(
        "wavm_caller_store8",
        Function::new_typed_with_env(store, env, caller_store8),
    );
    ns.insert(
        "wavm_caller_store32",
        Function::new_typed_with_env(store, env, caller_store32),
    );
    ns
}
