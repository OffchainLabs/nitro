// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The caller-relative memory hostios the WAVM library modules expect.
//!
//! `user_host.wasm` reaches its caller's memory through four imports —
//! `env.wavm_caller_{load8,load32,store8,store32}`. In the proof machine these
//! compile to `CallerModuleInternalCall`, so they resolve against whichever
//! module called the current frame rather than against user_host itself
//! (`prover::host::Hostio::body`, `prover::machine::Machine::step_n`).
//!
//! Wasmer has no such notion, so jit tracks the caller explicitly: whoever
//! invokes a `user_host` export first records the memory that export should
//! see. `caller_env::static_caller::StaticMem` inside user_host then walks that
//! memory a word at a time, which makes these four the hottest functions on the
//! path.

use std::{
    collections::HashMap,
    sync::{Arc, Mutex},
};

use arbutil::{Bytes32, evm::user::UserOutcomeKind};
use caller_env::GoRuntimeState;
use eyre::{Result, bail};
use prover::programs::{
    STYLUS_ENTRY_POINT,
    depth::STYLUS_STACK_LEFT,
    meter::{STYLUS_INK_LEFT, STYLUS_INK_STATUS},
};
use wasmer::{
    AsStoreMut, Engine, Exports, Extern, Function, FunctionEnv, FunctionEnvMut, Instance, Memory,
    Module, RuntimeError, StoreMut, Value,
};

use crate::cothread::WorkerChannel;

/// A Stylus program linked into this store by `wavm_link_module`.
///
/// The instance is compiled by the Stylus engine, so it carries the ink and
/// depth globals the middleware injects; the rest of the store is plain.
pub struct LinkedProgram {
    pub instance: Instance,
    pub memory: Memory,
}

/// A window onto a memory owned by another thread.
///
/// `replay.wasm` lives in the main thread's store, but `user_host` runs on the
/// cothread and must read its calldata and write its results. The two threads
/// strictly alternate — the main thread is blocked in `recv` for the whole time
/// the cothread holds this — so the pointer cannot be invalidated by a
/// concurrent `memory.grow` while it is in use.
///
/// # Safety
///
/// A `RawWindow` is only valid while the thread that produced it is parked
/// waiting for the cothread's reply. It is captured afresh on every crossing
/// rather than cached, so a memory that grew between crossings is picked up.
#[derive(Clone, Copy)]
pub struct RawWindow {
    ptr: *mut u8,
    len: usize,
}

// SAFETY: see the type's documentation — the owning thread is quiesced for the
// entire lifetime of the window.
unsafe impl Send for RawWindow {}

impl RawWindow {
    /// Captures the current base and length of `memory`.
    ///
    /// # Safety
    ///
    /// The caller must park the thread owning `memory` before handing the
    /// window over, and must not resume it until the window is out of use.
    pub unsafe fn capture(memory: &Memory, store: &impl wasmer::AsStoreRef) -> Self {
        let view = memory.view(store);
        Self {
            ptr: view.data_ptr(),
            len: view.data_size() as usize,
        }
    }

    fn bounds(&self, ptr: u32, len: usize) -> Result<usize> {
        let start = ptr as usize;
        match start.checked_add(len) {
            Some(end) if end <= self.len => Ok(start),
            _ => bail!(
                "out of bounds access at {ptr} for {len} bytes in a {} byte memory",
                self.len
            ),
        }
    }

    fn read(&self, ptr: u32, buf: &mut [u8]) -> Result<()> {
        let start = self.bounds(ptr, buf.len())?;
        // SAFETY: bounds-checked above, and the owning thread is parked.
        unsafe { buf.copy_from_slice(std::slice::from_raw_parts(self.ptr.add(start), buf.len())) };
        Ok(())
    }

    fn write(&self, ptr: u32, buf: &[u8]) -> Result<()> {
        let start = self.bounds(ptr, buf.len())?;
        // SAFETY: bounds-checked above, and the owning thread is parked.
        unsafe {
            std::slice::from_raw_parts_mut(self.ptr.add(start), buf.len()).copy_from_slice(buf)
        };
        Ok(())
    }
}

/// Who `user_host` is currently acting on behalf of.
///
/// In the proof machine this is implicit — `CallerModuleInternalCall` resolves
/// against the frame's caller module. Here it has to be tracked, because it
/// selects both the memory `wavm_caller_*` addresses and the instance the
/// caller-relative metering hostios (`user_ink_left` and friends) read.
#[derive(Clone)]
pub enum Caller {
    /// A linked Stylus program, calling a `vm_hooks` function via `forward`.
    Program(usize),
    /// A module in this store driving the `programs__*` entry points.
    Host(Memory),
    /// The same, but owned by the parked main thread — `replay.wasm`.
    Parked(RawWindow),
}

/// Host state for the store that owns `user_host.wasm`.
#[derive(Default)]
pub struct WavmEnv {
    /// Whoever is currently calling into `user_host`.
    caller: Option<Caller>,
    /// `user_host.wasm`'s own memory. Distinct from the caller's: a few
    /// hostios, `wavm_link_module` among them, are handed pointers into
    /// user_host's own linear memory rather than the caller's.
    user_host_memory: Option<Memory>,
    /// Programs linked so far. `wavm_link_module` returns a 1-based index into
    /// this, mirroring the module index the proof machine hands back.
    programs: Vec<LinkedProgram>,
    /// Activated Stylus programs, keyed by module hash, as supplied by the
    /// validation input.
    module_asms: HashMap<Bytes32, Vec<u8>>,
    /// Engine that compiled those artifacts. Kept separate from the store's
    /// own engine so the Stylus middleware never touches the library modules.
    stylus_engine: Option<Engine>,
    /// `forward.wasm`'s `vm_hooks__*` exports, keyed by mangled name. A linked
    /// program's `vm_hooks` imports bind to these, which is what routes its
    /// hostio calls into the loaded `user_host.wasm`.
    vm_hooks: HashMap<String, Extern>,
    /// `user_host.wasm`'s exported functions, so the dispatcher can run one by
    /// name on behalf of the other thread.
    user_host_exports: HashMap<String, Function>,
    /// The cothread's end of the rendezvous with the main thread. Absent until
    /// the cothread is spawned, which is what makes a program that tries to
    /// park say so plainly.
    channel: Option<Arc<WorkerChannel>>,
    /// The clock and PRNG, shared with `replay.wasm`'s store.
    go_state: Arc<Mutex<GoRuntimeState>>,
}

/// Calls an export of `user_host.wasm` with `caller` in effect for the call.
///
/// The caller cannot be an argument to the hostios that consult it — those are
/// invoked by wasm with exactly the arguments their importer declares, so a
/// `FunctionEnv` is their only channel to Rust state. Eight read it:
///
/// - `user_host.wasm` imports `env.wavm_caller_{load8,load32,store8,store32}` to reach the memory
///   of whoever called it, and `hostio.user_{ink_left,ink_status,set_ink}` to meter the running
///   program;
/// - a debug-built **Stylus program** imports `console.log_txt`, whose text lives in the program's
///   own memory, so it resolves through the caller too.
///
/// Making it an argument *here* is the next best thing, and the reason
/// [`WavmEnv::set_caller`] is private: the field can only be written for the
/// span of one call.
pub fn call_user_host<S: AsStoreMut>(
    store: &mut S,
    env: &FunctionEnv<WavmEnv>,
    export: &str,
    args: &[Value],
    caller: Caller,
) -> Result<Vec<Value>> {
    let func = env.as_ref(store).user_host_export(export)?.clone();
    let values = with_caller(store, env, caller, |store| {
        func.call(&mut store.as_store_mut(), args)
    })?;
    Ok(values.into())
}

/// Runs a linked Stylus program's entry point.
///
/// Takes no caller, and sets none: each hostio the program goes on to make
/// establishes its own, in [`vm_hook_trampoline`] or in `console.log_txt`.
/// Those are the only paths from a running program into caller-relative code —
/// `program_internal__set_done`, which runs from the host side, reads the
/// explicit-index metering forms instead.
pub fn call_program<S: AsStoreMut>(
    store: &mut S,
    env: &FunctionEnv<WavmEnv>,
    module: u32,
    args_len: u32,
) -> Result<u32> {
    let entry = {
        let data = env.as_ref(store);
        data.program_instance(module as usize)?
            .exports
            .get_typed_function::<u32, u32>(store, STYLUS_ENTRY_POINT)?
    };
    let status = entry.call(&mut store.as_store_mut(), args_len);

    // A trap becomes Failure, matching the recovery landing pad WAVM jumps to
    // when its cothread errors.
    Ok(status.unwrap_or(UserOutcomeKind::Failure as u32))
}

/// Runs `body` with `caller` in effect, restoring the previous caller after.
///
/// Restoring the *previous* caller rather than clearing is what makes nesting
/// work: a Stylus program that calls another leaves the outer program's frames
/// live, and they must resolve to the outer program again once it resumes.
fn with_caller<S: AsStoreMut, R>(
    store: &mut S,
    env: &FunctionEnv<WavmEnv>,
    caller: Caller,
    body: impl FnOnce(&mut S) -> R,
) -> R {
    let previous = env.as_mut(store).set_caller(Some(caller));
    let result = body(store);
    env.as_mut(store).set_caller(previous);
    result
}

impl WavmEnv {
    /// Records who the caller-relative hostios should act for, returning the
    /// previous one. Private: [`with_caller`] is the only way to set it, so
    /// that every write is paired with the restore that ends it.
    fn set_caller(&mut self, caller: Option<Caller>) -> Option<Caller> {
        std::mem::replace(&mut self.caller, caller)
    }

    pub fn set_user_host_memory(&mut self, memory: Memory) {
        self.user_host_memory = Some(memory);
    }

    pub fn set_programs_source(&mut self, engine: Engine, asms: HashMap<Bytes32, Vec<u8>>) {
        self.stylus_engine = Some(engine);
        self.module_asms = asms;
    }

    /// Records `user_host.wasm`'s exports so the dispatcher can run one by name
    /// on behalf of the parked thread.
    pub fn set_user_host_exports(&mut self, instance: &Instance) {
        self.user_host_exports = instance
            .exports
            .iter()
            .filter_map(|(name, external)| match external {
                Extern::Function(func) => Some((name.clone(), func.clone())),
                _ => None,
            })
            .collect();
    }

    pub fn user_host_export(&self, name: &str) -> Result<&Function> {
        match self.user_host_exports.get(name) {
            Some(func) => Ok(func),
            None => bail!("user_host has no export {name}"),
        }
    }

    /// Adopts the clock and PRNG `replay.wasm` is using.
    ///
    /// Sharing is not an optimisation: the proof machine has one
    /// `wasi_stub.wasm` instance serving both modules, so any `random_get` or
    /// `clock_time_get` user_host performs consumes from the same stream
    /// replay sees. Separate state would silently diverge.
    pub fn set_go_state(&mut self, go_state: Arc<Mutex<GoRuntimeState>>) {
        self.go_state = go_state;
    }

    fn go_state(&self) -> std::sync::MutexGuard<'_, GoRuntimeState> {
        self.go_state.lock().expect("go runtime state poisoned")
    }

    pub fn set_channel(&mut self, channel: Arc<WorkerChannel>) {
        self.channel = Some(channel);
    }

    pub fn channel(&self) -> Result<Arc<WorkerChannel>> {
        match &self.channel {
            Some(channel) => Ok(channel.clone()),
            // Reached when a program calls back into the host but jit was not
            // set up with a second stack to park it on.
            None => bail!(
                "this program calls back into the host mid-execution, \
                           which needs the cothread"
            ),
        }
    }

    /// Registers `forward.wasm`'s exports as the `vm_hooks` a linked program
    /// binds against. Only the `vm_hooks__*` ones are relevant; the rest of
    /// forward's surface is not importable by a user program.
    pub fn set_vm_hooks(&mut self, instance: &Instance) {
        self.vm_hooks = instance
            .exports
            .iter()
            .filter(|(name, _)| name.starts_with("vm_hooks__"))
            .map(|(name, external)| (name.clone(), external.clone()))
            .collect();
    }

    fn caller(&self) -> Result<&Caller> {
        match &self.caller {
            Some(caller) => Ok(caller),
            // A library module reached a caller-relative hostio with no caller
            // established. That is a wiring bug in jit, not something a guest
            // can provoke.
            None => bail!("caller-relative hostio invoked with no caller"),
        }
    }

    /// The memory `wavm_caller_*` addresses right now, if it lives in this
    /// store. `None` means the caller is the parked thread's, reached through
    /// a [`RawWindow`] instead.
    fn caller_memory(&self) -> Result<Option<Memory>> {
        match self.caller()? {
            Caller::Host(memory) => Ok(Some(memory.clone())),
            Caller::Program(index) => Ok(Some(self.program(*index)?.memory.clone())),
            Caller::Parked(_) => Ok(None),
        }
    }

    fn parked_window(&self) -> Option<RawWindow> {
        match self.caller.as_ref()? {
            Caller::Parked(window) => Some(*window),
            _ => None,
        }
    }

    /// A linked program, for callers that need to drive or inspect it — the
    /// cothread calls `user_entrypoint` through this.
    pub fn program_instance(&self, index: usize) -> Result<&Instance> {
        Ok(&self.program(index)?.instance)
    }

    /// Resolves the 1-based module index `wavm_link_module` handed out.
    fn program(&self, index: usize) -> Result<&LinkedProgram> {
        match index.checked_sub(1).and_then(|i| self.programs.get(i)) {
            Some(program) => Ok(program),
            None => bail!("no linked program with module index {index}"),
        }
    }
}

/// Reads `len` bytes at `ptr` from the caller's memory, bounds-checked.
fn read(env: &mut FunctionEnvMut<WavmEnv>, ptr: u32, buf: &mut [u8]) -> Result<(), RuntimeError> {
    let (data, store) = env.data_and_store_mut();
    if let Some(window) = data.parked_window() {
        return window.read(ptr, buf).map_err(err);
    }
    let memory = data.caller_memory().map_err(err)?.expect("checked above");
    memory
        .view(&store)
        .read(ptr.into(), buf)
        .map_err(|e| RuntimeError::new(format!("wavm_caller read at {ptr}: {e}")))
}

/// Writes `buf` at `ptr` into the caller's memory, bounds-checked.
fn write(env: &mut FunctionEnvMut<WavmEnv>, ptr: u32, buf: &[u8]) -> Result<(), RuntimeError> {
    let (data, store) = env.data_and_store_mut();
    if let Some(window) = data.parked_window() {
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

fn caller_load8(mut env: FunctionEnvMut<WavmEnv>, ptr: u32) -> Result<u32, RuntimeError> {
    let mut buf = [0u8; 1];
    read(&mut env, ptr, &mut buf)?;
    Ok(buf[0].into())
}

fn caller_load32(mut env: FunctionEnvMut<WavmEnv>, ptr: u32) -> Result<u32, RuntimeError> {
    let mut buf = [0u8; 4];
    read(&mut env, ptr, &mut buf)?;
    Ok(u32::from_le_bytes(buf))
}

fn caller_store8(
    mut env: FunctionEnvMut<WavmEnv>,
    ptr: u32,
    value: u32,
) -> Result<(), RuntimeError> {
    write(&mut env, ptr, &[value as u8])
}

fn caller_store32(
    mut env: FunctionEnvMut<WavmEnv>,
    ptr: u32,
    value: u32,
) -> Result<(), RuntimeError> {
    write(&mut env, ptr, &value.to_le_bytes())
}

/// Reads a global off a linked program, by the name the Stylus middleware
/// gives it.
fn get_global<T>(env: &mut FunctionEnvMut<WavmEnv>, index: usize, name: &str) -> Result<T>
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
    env: &mut FunctionEnvMut<WavmEnv>,
    index: usize,
    name: &str,
    value: impl Into<Value>,
) -> Result<()> {
    let (data, mut store) = env.data_and_store_mut();
    let global = data.program(index)?.instance.exports.get_global(name)?;
    Ok(global.set(&mut store, value.into())?)
}

/// Resolves the module index for the caller-relative metering hostios.
fn caller_index(env: &FunctionEnvMut<WavmEnv>) -> Result<usize> {
    match env.data().caller()? {
        Caller::Program(index) => Ok(*index),
        // Only a Stylus program carries the middleware's globals; the module
        // driving the `programs__*` entry points is not metered.
        Caller::Host(_) | Caller::Parked(_) => {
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
fn link_module(mut env: FunctionEnvMut<WavmEnv>, hash_ptr: u32) -> Result<u32, RuntimeError> {
    let link = |env: &mut FunctionEnvMut<WavmEnv>| -> Result<u32> {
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

fn unlink_module(mut env: FunctionEnvMut<WavmEnv>) {
    env.data_mut().programs.pop();
}

/// The `hostio` namespace as `user_host.wasm` imports it.
///
/// `program_exec.wasm` imports a different pair from the same namespace —
/// `program_call_main` and `program_continue` — but it is instantiated in the
/// main thread's store, so those are built there instead by
/// [`crate::loaded_host::program_exec_hostios`]. Defining them here as well
/// would leave this store offering functions nothing in it imports, and would
/// turn a program_exec instantiated on the wrong side into a runtime error
/// rather than an unresolved import.
pub fn user_host_hostios(store: &mut StoreMut, env: &FunctionEnv<WavmEnv>) -> Exports {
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
    // `WavmEnv::channels` says so rather than deadlocking.
    func!("program_request", |mut env: FunctionEnvMut<WavmEnv>,
                              id: u32|
     -> Result<u32, RuntimeError> {
        crate::cothread::worker::park(&mut env, id).map_err(err)
    });

    // Explicit-index forms, used from the `programs__*` direction.
    func!("program_ink_left", |mut env: FunctionEnvMut<WavmEnv>,
                               module: u32|
     -> Result<u64, RuntimeError> {
        get_global(&mut env, module as usize, STYLUS_INK_LEFT).map_err(err)
    });
    func!("program_ink_status", |mut env: FunctionEnvMut<WavmEnv>,
                                 module: u32|
     -> Result<u32, RuntimeError> {
        get_global(&mut env, module as usize, STYLUS_INK_STATUS).map_err(err)
    });
    func!("program_set_ink", |mut env: FunctionEnvMut<WavmEnv>,
                              module: u32,
                              ink: u64|
     -> Result<(), RuntimeError> {
        set_global(&mut env, module as usize, STYLUS_INK_LEFT, ink).map_err(err)?;
        set_global(&mut env, module as usize, STYLUS_INK_STATUS, 0u32).map_err(err)
    });
    func!("program_stack_left", |mut env: FunctionEnvMut<WavmEnv>,
                                 module: u32|
     -> Result<u32, RuntimeError> {
        get_global(&mut env, module as usize, STYLUS_STACK_LEFT).map_err(err)
    });
    func!("program_set_stack", |mut env: FunctionEnvMut<WavmEnv>,
                                module: u32,
                                stack: u32|
     -> Result<(), RuntimeError> {
        set_global(&mut env, module as usize, STYLUS_STACK_LEFT, stack).map_err(err)
    });
    func!("program_memory_size", |mut env: FunctionEnvMut<WavmEnv>,
                                  module: u32|
     -> Result<u32, RuntimeError> {
        let (data, store) = env.data_and_store_mut();
        let memory = data.program(module as usize).map_err(err)?.memory.clone();
        Ok(memory.view(&store).size().0)
    });

    // Caller-relative forms, used when user_host is reached through `forward`
    // and the running program is implicit.
    func!(
        "user_ink_left",
        |mut env: FunctionEnvMut<WavmEnv>| -> Result<u64, RuntimeError> {
            let index = caller_index(&env).map_err(err)?;
            get_global(&mut env, index, STYLUS_INK_LEFT).map_err(err)
        }
    );
    func!(
        "user_ink_status",
        |mut env: FunctionEnvMut<WavmEnv>| -> Result<u32, RuntimeError> {
            let index = caller_index(&env).map_err(err)?;
            get_global(&mut env, index, STYLUS_INK_STATUS).map_err(err)
        }
    );
    func!("user_set_ink", |mut env: FunctionEnvMut<WavmEnv>,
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
/// [`call_user_host`], which does the same for the host side; between them,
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
    env: &FunctionEnv<WavmEnv>,
    target: &Function,
    program: usize,
) -> Function {
    let ty = target.ty(store);
    let target = target.clone();
    Function::new_with_env(store, env, ty, move |mut env, args| {
        let handle = env.as_ref();
        let target = target.clone();
        let values = with_caller(&mut env, &handle, Caller::Program(program), |store| {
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
fn console_hostios(store: &mut StoreMut, env: &FunctionEnv<WavmEnv>, program: usize) -> Exports {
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
            move |mut env: FunctionEnvMut<WavmEnv>,
                  ptr: u32,
                  len: u32|
                  -> Result<(), RuntimeError> {
                let handle = env.as_ref();
                let mut text = vec![0u8; len as usize];
                with_caller(&mut env, &handle, Caller::Program(program), |env| {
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
pub fn env_hostios(store: &mut StoreMut, env: &FunctionEnv<WavmEnv>) -> Exports {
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

// The wasip1 surface `user_host.wasm` pulls in through Rust's std. In the
// proof machine one `wasi_stub.wasm` instance serves both it and
// `replay.wasm`, so the clock and PRNG below are the same ones replay draws
// from — see `WavmEnv::set_go_state`.

impl caller_env::ExecEnv for WavmEnv {
    fn advance_time(&mut self, ns: u64) {
        self.go_state().time += ns;
    }

    fn get_time(&self) -> u64 {
        self.go_state().time
    }

    fn next_rand_u32(&mut self) -> u32 {
        use rand::Rng;
        self.go_state().rng.next_u32()
    }

    fn print_string(&mut self, bytes: &[u8]) {
        eprintln!("JIT: user_host says: {}", String::from_utf8_lossy(bytes));
    }
}

impl caller_env::wasmer_traits::HasMemory for WavmEnv {
    fn memory(&self) -> Memory {
        // wasi writes into whichever module called it, and only user_host
        // imports this namespace.
        self.user_host_memory
            .clone()
            .expect("user_host's memory was not registered before a wasi call")
    }
}
