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

use std::{collections::HashMap, path::Path};

use eyre::{Result, bail};
use wasmer::{Engine, Extern, Imports, Instance, Module, Store};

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
pub(crate) struct Linker {
    /// Exported functions, keyed by their raw (already mangled) export name.
    available: HashMap<String, Extern>,
}

impl Linker {
    pub(crate) fn new() -> Self {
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
    pub(crate) fn instantiate(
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

/// The main binary a machine directory holds, beside the libraries below.
pub(crate) const REPLAY_WASM: &str = "replay.wasm";

/// The library modules, compiled but not yet instantiated.
///
/// Compilation is separated from instantiation because of the fork.
/// `WasmEnv::acquire_input` forks on the first wavmio call, and wasmer compiles
/// through rayon: the child inherits rayon's pool structures but none of its
/// worker threads, so a `Module::new` after the fork waits on a latch nothing
/// will ever satisfy. Compiling in the parent sidesteps that entirely, and the
/// children get the result for free through copy-on-write.
pub struct CompiledLibraries {
    engine: Engine,
    user_host: Module,
    forward: Module,
    program_exec: Module,
}

impl CompiledLibraries {
    /// Compiles `user_host.wasm`, `forward.wasm` and `program_exec.wasm`.
    ///
    /// Must be called before any fork — see the type's documentation.
    pub fn compile(dir: &Path, engine: Engine) -> Result<Self> {
        let read = |name: &str| -> Result<Module> {
            let path = dir.join(name);
            if !path.exists() {
                bail!(
                    "{} has no {name}; this machine directory predates jit loading the \
                     library modules, so it cannot be validated by this binary",
                    dir.display()
                );
            }
            Ok(Module::new(&engine, std::fs::read(&path)?)?)
        };
        Ok(Self {
            user_host: read("user_host.wasm")?,
            forward: read("forward.wasm")?,
            program_exec: read("program_exec.wasm")?,
            engine,
        })
    }

    /// The compiled `program_exec.wasm`, which is instantiated in the replay
    /// store rather than the Stylus host store.
    pub fn program_exec(&self) -> &Module {
        &self.program_exec
    }

    /// The compiled `user_host.wasm` and `forward.wasm`, and the engine that
    /// produced all three. Only [`crate::stylus_host::build_store`] needs
    /// these: the store it builds must run on the engine they were compiled
    /// with, so handing out the modules without it would be a mismatch waiting
    /// to happen.
    pub(crate) fn user_host(&self) -> &Module {
        &self.user_host
    }

    pub(crate) fn forward(&self) -> &Module {
        &self.forward
    }

    pub(crate) fn engine(&self) -> &Engine {
        &self.engine
    }
}
