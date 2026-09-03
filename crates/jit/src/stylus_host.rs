// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The **Stylus host store**: `user_host.wasm`, `forward.wasm`, and every
//! Stylus program linked into them.
//!
//! This is the store that lives on the cothread. [`build_store`] constructs it,
//! [`StylusHostEnv`] is its host state, and [`hostios`] holds the import tables
//! the modules in it reach for. Its counterpart is [`crate::machine`], which
//! does the same for the replay store.
//!
//! # Who is calling `user_host`, and how it knows
//!
//! `user_host.wasm` reaches its caller's memory through four imports —
//! `env.wavm_caller_{load8,load32,store8,store32}`. In the proof machine these
//! compile to `CallerModuleInternalCall`, so they resolve against whichever
//! module called the current frame rather than against user_host itself
//! (`prover::host::Hostio::body`, `prover::machine::Machine::step_n`).
//!
//! Wasmer has no such notion, so jit tracks it explicitly in [`CallerModule`]:
//! whoever crosses into a `user_host` export names itself for the duration of
//! that crossing, so no ambient caller spans a program's execution.
//! `caller_env::static_caller::StaticMem` inside user_host then walks that
//! memory a word at a time, which makes those four the hottest functions on the
//! path.

use std::{
    collections::HashMap,
    sync::{Arc, Mutex},
};

use arbutil::{Bytes32, evm::user::UserOutcomeKind};
use caller_env::GoRuntimeState;
use eyre::{Result, bail};
use prover::programs::STYLUS_ENTRY_POINT;
use wasmer::{
    AsStoreMut, Engine, Extern, Function, FunctionEnv, FunctionEnvMut, Imports, Instance, Memory,
    RuntimeError, Store, Value,
};

use crate::{
    bridge::{Request, Response, StylusHostBridge, WorkerChannel},
    link::{CompiledLibraries, Linker},
};

pub mod hostios;

/// Builds the Stylus host store: `user_host.wasm`, `forward.wasm` and, later,
/// the Stylus programs they run.
///
/// `go_state` is the clock and PRNG `replay.wasm` is already using. The proof
/// machine serves both modules from a single `wasi_stub.wasm` instance, so
/// they share one stream; giving user_host its own would silently desync what
/// replay sees.
///
/// The returned store is not yet on a cothread. Handing it over is
/// [`StylusHostStore::spawn`]'s job.
pub fn build_store(
    libraries: &CompiledLibraries,
    stylus_engine: Engine,
    asms: HashMap<Bytes32, Vec<u8>>,
    go_state: Arc<Mutex<GoRuntimeState>>,
) -> Result<StylusHostStore> {
    let mut store = Store::new(libraries.engine().clone());
    let env = FunctionEnv::new(&mut store, StylusHostEnv::default());
    {
        let data = env.as_mut(&mut store);
        data.set_programs_source(stylus_engine, asms);
        data.set_go_state(go_state);
    }

    let mut host = Imports::new();
    host.register_namespace("env", hostios::env_hostios(&mut store.as_store_mut(), &env));
    host.register_namespace(
        "hostio",
        hostios::user_host_hostios(&mut store.as_store_mut(), &env),
    );

    // `exports` deliberately omits proc_exit, leaving how a guest exit
    // surfaces to the embedder. A library module calling it is a panic
    // unwinding out of user_host, which must not take the process down.
    let mut wasi = caller_env::wasip1_stub::host::exports(&mut store.as_store_mut(), &env);
    wasi.insert(
        "proc_exit",
        Function::new_typed(&mut store, |code: u32| -> Result<(), RuntimeError> {
            Err(RuntimeError::new(format!(
                "a library module called proc_exit({code})"
            )))
        }),
    );
    host.register_namespace("wasi_snapshot_preview1", wasi);

    // user_host imports forward.set_trap while forward imports 42 symbols from
    // user_host, so the two cannot be instantiated in either order. The prover
    // has no such constraint — it collects every library's exports before
    // linking any — so this trampoline stands in for set_trap until forward
    // exists. One forward declaration beats forward's 42, and implementing
    // set_trap natively would put trap semantics back into jit.
    let trap = Arc::new(std::sync::OnceLock::<Function>::new());
    let trap_env = FunctionEnv::new(&mut store, trap.clone());
    host.define(
        "forward",
        "set_trap",
        Function::new_typed_with_env(
            &mut store,
            &trap_env,
            |mut env: FunctionEnvMut<Arc<std::sync::OnceLock<Function>>>| -> Result<(), RuntimeError> {
                let target = env.data().get().cloned();
                let Some(target) = target else {
                    return Err(RuntimeError::new("set_trap before forward.wasm was linked"));
                };
                target.call(&mut env.as_store_mut(), &[])?;
                Ok(())
            },
        ),
    );

    let mut linker = Linker::new();
    let user_host = linker.instantiate(&mut store, libraries.user_host(), &host)?;
    let forward = linker.instantiate(&mut store, libraries.forward(), &Imports::new())?;
    if trap
        .set(forward.exports.get_function("forward__set_trap")?.clone())
        .is_err()
    {
        bail!("forward.set_trap was bound twice");
    }

    {
        let data = env.as_mut(&mut store);
        data.set_user_host_memory(user_host.exports.get_memory("memory")?.clone());
        data.set_vm_hooks(&forward);
        data.set_user_host_exports(&user_host);
    }
    Ok(StylusHostStore {
        store,
        env,
        user_host,
    })
}

/// The Stylus host store and the handles into it that are only meaningful
/// together.
///
/// `env` and `user_host` are `StoreHandle`s resolved against `store` — wasmer
/// keeps a `FunctionEnv`'s data inside the store's object arena rather than in
/// the handle, so pairing either with a *different* store is a runtime fault
/// the type system would otherwise not catch. The fields are private and
/// [`spawn`](Self::spawn) is the only way out, so that mispairing is
/// inexpressible.
///
/// This is also why the store cannot simply live in [`StylusHostEnv`]: the env
/// is owned *by* the store, and reaching it already requires a store reference.
pub struct StylusHostStore {
    store: Store,
    env: FunctionEnv<StylusHostEnv>,
    /// The instantiated `user_host.wasm`.
    ///
    /// Nothing running reads this: `build_store` already cached the exports and
    /// memory the host path needs into `env`, so the instance itself is only
    /// kept alive by `store`. Tests use it to enumerate the real export set.
    #[cfg_attr(not(test), allow(dead_code))]
    user_host: Instance,
}

impl StylusHostStore {
    /// Moves this store onto a cothread and returns the main thread's handle
    /// on it.
    ///
    /// Consuming `self` is the point: after this returns, the store exists only
    /// on that thread, and the only way to reach it is through the returned
    /// [`StylusHostBridge`].
    pub fn spawn(mut self) -> Result<StylusHostBridge> {
        let (bridge, channel) = StylusHostBridge::rendezvous();
        self.env.as_mut(&mut self.store).set_channel(channel);

        std::thread::Builder::new()
            .name("jit-stylus-host".into())
            // A parked program_request nests another dispatcher on this stack,
            // and a Stylus program may recurse to its configured depth, so the
            // default stack is not enough.
            .stack_size(64 * 1024 * 1024)
            .spawn(move || self.main_loop())?;

        Ok(bridge)
    }

    /// The cothread's top-level loop, with nothing parked.
    ///
    /// Takes `self` by value because the cothread owns the store outright: when
    /// this returns, the store drops *on this thread*. That is what lets
    /// shutdown be a plain disconnect with no join — see [`StylusHostBridge`].
    fn main_loop(mut self) {
        // Set by `spawn` a moment ago, so this cannot fail. Returning drops the
        // store, which disconnects the main thread rather than hanging it.
        let Ok(channel) = self.env.as_ref(&self.store).channel() else {
            eprintln!("JIT: the Stylus host cothread started with no channel");
            return;
        };

        // Ends when the handle drops: it holds the only sender, so `recv`
        // then fails.
        while let Ok(request) = channel.recv_request() {
            let response = match Self::dispatch(&mut self.store, &self.env, request) {
                // Nothing is parked, so there is nothing to resume: the two
                // sides disagree about the state of the machine.
                Ok(Dispatched::Resume(_)) => {
                    Response::Failed("resume with no program parked".into())
                }
                Ok(Dispatched::Respond(response)) => response,
                Err(error) => Response::Failed(error.to_string()),
            };
            if channel.send_response(response).is_err() {
                break; // the main thread is gone
            }
        }
    }

    /// The dispatcher a parked program runs, entered from `program_request`.
    ///
    /// Services calls from the main thread — `get_request`, `set_response` and
    /// the rest — by re-entering this store, and returns when told to resume.
    /// That re-entry is safe by construction: `user_host::send_request`
    /// deliberately holds no Rust borrows across the boundary so that exactly
    /// these callbacks can run
    /// (`crates/wasm-libraries/user-host/src/program.rs`).
    ///
    /// Associated rather than a method, and that is forced: this runs inside
    /// the `program_request` hostio, where wasmer supplies only a
    /// `FunctionEnvMut` — no `StylusHostStore` value is reachable, because the
    /// one that exists is in [`main_loop`](Self::main_loop)'s frame, mutably
    /// borrowed by the call in progress.
    pub(super) fn park(env: &mut FunctionEnvMut<StylusHostEnv>, id: u32) -> Result<u32> {
        let channel = env.data().channel()?;
        channel.send_response(Response::Parked(id))?;

        let handle = env.as_ref();
        loop {
            let request = channel.recv_request()?;
            match Self::dispatch(env, &handle, request) {
                Ok(Dispatched::Resume(id)) => return Ok(id),
                Ok(Dispatched::Respond(response)) => channel.send_response(response)?,
                Err(error) => channel.send_response(Response::Failed(error.to_string()))?,
            }
        }
    }

    /// Handles one request.
    ///
    /// Both loops share this so that a nested program — a Stylus contract
    /// calling another — is entered the same way whether or not something is
    /// already parked. Generic over the store for the same reason
    /// [`park`](Self::park) is associated: `main_loop` holds an owned
    /// `&mut Store`, while `park` has only a borrowed `FunctionEnvMut`.
    fn dispatch(
        store: &mut impl AsStoreMut,
        env: &FunctionEnv<StylusHostEnv>,
        request: Request,
    ) -> Result<Dispatched> {
        match request {
            Request::CallUserHost {
                export,
                args,
                caller,
            } => Ok(Dispatched::Respond(
                match call_user_host(store, env, &export, &args, CallerModule::Parked(caller)) {
                    Ok(values) => Response::Returned(values),
                    Err(error) => Response::Failed(error.to_string()),
                },
            )),
            // A program entered while another is parked nests on this stack,
            // which is how the proof machine's FIFO cothreads behave: the inner
            // program runs to its own park or completion before the outer one
            // resumes.
            Request::EnterProgram { module, args_len } => Ok(Dispatched::Respond(
                Response::Finished(call_program(store, env, module, args_len)?),
            )),
            Request::Resume(id) => Ok(Dispatched::Resume(id)),
        }
    }
}

/// What handling one request produced.
enum Dispatched {
    /// Reply with this and keep serving.
    Respond(Response),
    /// Told to resume; only a parked dispatcher can act on this.
    Resume(u32),
}

/// Reaching into the store without moving it to a cothread.
///
/// Test-only on purpose: [`StylusHostStore::spawn`] is the whole of the running
/// system's interface to this type, and these would let production code pair
/// the store with a foreign handle again. Tests need them to drive
/// `user_host.wasm` in-process, which is what makes the loaded modules
/// assertable without a live cothread.
#[cfg(test)]
impl StylusHostStore {
    pub(crate) fn store(&self) -> &Store {
        &self.store
    }

    pub(crate) fn store_mut(&mut self) -> &mut Store {
        &mut self.store
    }

    pub(crate) fn env(&self) -> &FunctionEnv<StylusHostEnv> {
        &self.env
    }

    pub(crate) fn user_host(&self) -> &Instance {
        &self.user_host
    }

    /// Both halves at once, for the callers that build imports against this
    /// store and so need to borrow the arena and the handle together.
    pub(crate) fn parts(&mut self) -> (&mut Store, &FunctionEnv<StylusHostEnv>) {
        (&mut self.store, &self.env)
    }

    /// Runs a `user_host` export against this store directly, standing in for
    /// what [`StylusHostStore::dispatch`] does on the cothread.
    pub(crate) fn call_user_host(
        &mut self,
        export: &str,
        args: &[Value],
        caller: CallerModule,
    ) -> Result<Vec<Value>> {
        call_user_host(&mut self.store, &self.env, export, args, caller)
    }
}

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
pub enum CallerModule {
    /// A linked Stylus program, calling a `vm_hooks` function via `forward`.
    Program(usize),
    /// A module in this store driving the `programs__*` entry points.
    Host(Memory),
    /// The same, but owned by the parked main thread — `replay.wasm`.
    Parked(RawWindow),
}

/// Host state for the store that owns `user_host.wasm`.
#[derive(Default)]
pub struct StylusHostEnv {
    /// Whoever is currently calling into `user_host`.
    caller: Option<CallerModule>,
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
/// `StylusHostEnv::set_caller` is private: the field can only be written for the
/// span of one call.
pub fn call_user_host<S: AsStoreMut>(
    store: &mut S,
    env: &FunctionEnv<StylusHostEnv>,
    export: &str,
    args: &[Value],
    caller: CallerModule,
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
/// establishes its own, in `hostios::vm_hook_trampoline` or in `console.log_txt`.
/// Those are the only paths from a running program into caller-relative code —
/// `program_internal__set_done`, which runs from the host side, reads the
/// explicit-index metering forms instead.
pub fn call_program<S: AsStoreMut>(
    store: &mut S,
    env: &FunctionEnv<StylusHostEnv>,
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
    env: &FunctionEnv<StylusHostEnv>,
    caller: CallerModule,
    body: impl FnOnce(&mut S) -> R,
) -> R {
    let previous = env.as_mut(store).set_caller(Some(caller));
    let result = body(store);
    env.as_mut(store).set_caller(previous);
    result
}

impl StylusHostEnv {
    /// Records who the caller-relative hostios should act for, returning the
    /// previous one. Private: [`with_caller`] is the only way to set it, so
    /// that every write is paired with the restore that ends it.
    fn set_caller(&mut self, caller: Option<CallerModule>) -> Option<CallerModule> {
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

    fn caller(&self) -> Result<&CallerModule> {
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
            CallerModule::Host(memory) => Ok(Some(memory.clone())),
            CallerModule::Program(index) => Ok(Some(self.program(*index)?.memory.clone())),
            CallerModule::Parked(_) => Ok(None),
        }
    }

    fn parked_window(&self) -> Option<RawWindow> {
        match self.caller.as_ref()? {
            CallerModule::Parked(window) => Some(*window),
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

// The wasip1 surface `user_host.wasm` pulls in through Rust's std. In the
// proof machine one `wasi_stub.wasm` instance serves both it and
// `replay.wasm`, so the clock and PRNG below are the same ones replay draws
// from — see `StylusHostEnv::set_go_state`.

impl caller_env::ExecEnv for StylusHostEnv {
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

impl caller_env::wasmer_traits::HasMemory for StylusHostEnv {
    fn memory(&self) -> Memory {
        // wasi writes into whichever module called it, and only user_host
        // imports this namespace.
        self.user_host_memory
            .clone()
            .expect("user_host's memory was not registered before a wasi call")
    }
}
