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

use std::collections::HashMap;

use eyre::{Result, bail};
use wasmer::{Extern, Imports, Instance, Module, Store};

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
