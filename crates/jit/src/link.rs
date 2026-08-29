// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Linking of the WAVM library modules under wasmer.
//!
//! The proof machine links `replay.wasm` against a fixed set of library
//! modules by mangled symbol: an import `(module, name)` is satisfied by the
//! export `{module}__{name}` of some previously loaded library
//! (`prover::machine::Module::from_binary`). Reproducing that rule here is what
//! lets jit run the very same `user_host.wasm` bytes the prover does, instead
//! of a native reimplementation that has to be kept in lockstep with them.

use std::{
    collections::HashMap,
    path::Path,
    sync::{Arc, Mutex},
};

use arbutil::Bytes32;
use eyre::{Result, bail};
use wasmer::{
    AsStoreMut, Engine, Extern, Function, FunctionEnv, FunctionEnvMut, Imports, Instance, Module,
    RuntimeError, Store,
};

use crate::wavm_env::{self, WavmEnv};

/// Marks an import that must be resolved against the *caller's* module rather
/// than the importer's. The prover strips this prefix before qualifying the
/// name and emits `CrossModuleForward` instead of `CrossModuleCall`
/// (`prover::machine::Module::FORWARDING_PREFIX`).
///
/// Only `forward.wasm` uses it. Under wasmer the call itself is an ordinary
/// direct call; what the prefix changes is which memory `wavm_caller_*` sees,
/// which the caller-window stack handles separately.
const FORWARDING_PREFIX: &str = "arbitrator_forward__";

/// Accumulates the exports of already-instantiated modules and resolves later
/// modules' imports against them.
///
/// Instantiation order matters and mirrors the prover's: every library must be
/// linked before the module that imports from it.
#[derive(Default)]
pub struct Linker {
    /// Exported functions, keyed by their raw (already mangled) export name.
    available: HashMap<String, Extern>,
}

impl Linker {
    pub fn new() -> Self {
        Self::default()
    }

    /// Applies the prover's naming rule to a single import.
    fn resolve(&self, module: &str, name: &str) -> Option<&Extern> {
        let name = name.strip_prefix(FORWARDING_PREFIX).unwrap_or(name);
        self.available.get(&format!("{module}__{name}"))
    }

    /// Instantiates `module`, satisfying each import from a previously linked
    /// library first and from `host` second, then records its exports for
    /// later modules.
    ///
    /// An import that matches neither is a hard error. Stubbing it would let a
    /// version mismatch between the jit binary and the machine directory
    /// resurface as wrong-but-running behaviour, which is the failure mode
    /// this whole mechanism exists to remove.
    pub fn instantiate(
        &mut self,
        store: &mut Store,
        module: &Module,
        host: &Imports,
    ) -> Result<Instance> {
        let mut imports = Imports::new();
        let mut missing = Vec::new();

        for import in module.imports() {
            let (ns, name) = (import.module(), import.name());
            let resolved = self
                .resolve(ns, name)
                .cloned()
                .or_else(|| host.get_export(ns, name));

            match resolved {
                Some(external) => imports.define(ns, name, external),
                None => missing.push(format!("{ns}.{name}")),
            }
        }

        if !missing.is_empty() {
            bail!("unresolved imports: {}", missing.join(", "));
        }

        let instance = Instance::new(store, module, &imports)?;

        // Only functions participate in cross-module linking; memories and
        // globals are private to their module, exactly as in the prover.
        for (name, external) in instance.exports.iter() {
            if matches!(external, Extern::Function(_)) {
                self.available.insert(name.clone(), external.clone());
            }
        }
        Ok(instance)
    }
}

/// The library modules a machine directory must carry for jit to load rather
/// than reimplement them.
pub const REQUIRED_LIBRARIES: [&str; 3] = ["user_host.wasm", "forward.wasm", "program_exec.wasm"];

/// Builds the store that holds `user_host.wasm`, `forward.wasm` and, later, the
/// Stylus programs they run.
///
/// `go_state` is the clock and PRNG `replay.wasm` is already using. The proof
/// machine serves both modules from a single `wasi_stub.wasm` instance, so
/// they share one stream; giving user_host its own would silently desync what
/// replay sees.
///
/// The returned store is not yet on a cothread. Handing it over is
/// [`crate::cothread::Cothread::spawn`]'s job, and must happen after any fork:
/// `WasmEnv::acquire_input` forks on the first wavmio call and relies on the
/// process being single-threaded at that point.
pub fn load_libraries(
    dir: &Path,
    stylus_engine: Engine,
    asms: HashMap<Bytes32, Vec<u8>>,
    mut store: Store,
    go_state: Arc<Mutex<caller_env::GoRuntimeState>>,
) -> Result<(Store, FunctionEnv<WavmEnv>, Instance)> {
    for name in REQUIRED_LIBRARIES {
        if !dir.join(name).exists() {
            bail!(
                "{} has no {name}; this machine directory predates jit loading the \
                 library modules, so it cannot be validated by this binary",
                dir.display()
            );
        }
    }

    let env = FunctionEnv::new(&mut store, WavmEnv::default());
    {
        let data = env.as_mut(&mut store);
        data.set_programs_source(stylus_engine, asms);
        data.set_go_state(go_state);
    }

    let mut host = Imports::new();
    host.register_namespace("env", wavm_env::exports(&mut store.as_store_mut(), &env));
    host.register_namespace(
        "hostio",
        wavm_env::hostio_exports(&mut store.as_store_mut(), &env),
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
    let trap = std::sync::Arc::new(std::sync::OnceLock::<Function>::new());
    let trap_env = FunctionEnv::new(&mut store, trap.clone());
    host.define(
        "forward",
        "set_trap",
        Function::new_typed_with_env(
            &mut store,
            &trap_env,
            |mut env: FunctionEnvMut<std::sync::Arc<std::sync::OnceLock<Function>>>|
             -> Result<(), RuntimeError> {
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
    let user_host_module = Module::new(&store, std::fs::read(dir.join("user_host.wasm"))?)?;
    let user_host = linker.instantiate(&mut store, &user_host_module, &host)?;
    let forward_module = Module::new(&store, std::fs::read(dir.join("forward.wasm"))?)?;
    let forward = linker.instantiate(&mut store, &forward_module, &Imports::new())?;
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
    Ok((store, env, user_host))
}
