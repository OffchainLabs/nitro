// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Rewrites `arb-replay.wasm` to the replay machine's host ABI and validates
//! its import table.

use eyre::{Result, bail, ensure};
use wasm_encoder::{EntityType, ImportSection, Module, RawSection};
use wasmparser::{Parser, Payload, TypeRef};

/// Host modules a replay binary may import from.
const ALLOWED_MODULES: [&str; 6] = [
    "arbcompress",
    "arbcrypto",
    "hooks",
    "programs",
    "wasi_snapshot_preview1",
    "wavmio",
];

/// Imports that must be present after the rewrite.
const REQUIRED_IMPORTS: [(&str, &str); 2] =
    [("arbcrypto", "keccak256"), ("arbcrypto", "ecrecovery")];

/// Applies the machine host ABI: renames alloy's `vm_hooks.native_keccak256`
/// import (module name hardcoded upstream; signature identical) to
/// `arbcrypto.keccak256`, then validates the import table. Fail-closed: a
/// binary that would misbind under wavm is never returned.
///
/// `skip_required_imports` is for development builds that cannot carry every
/// import the machines resolve (the MEL0 stand-in, NIT-5889, never recovers a
/// signature). The production artifact must never be built with it.
pub fn apply_host_abi(wasm: &[u8], skip_required_imports: bool) -> Result<Vec<u8>> {
    let rewritten = rename_keccak_import(wasm)?;
    check_import_table(&rewritten, skip_required_imports)?;
    Ok(rewritten)
}

/// Copies every section verbatim except imports, which are re-encoded with
/// `vm_hooks.native_keccak256` renamed. Without the rename, wavm would bind
/// the import to the metered Stylus hostio of the same name, trapping outside
/// user-program execution and reading the wrong memory inside it.
fn rename_keccak_import(wasm: &[u8]) -> Result<Vec<u8>> {
    let mut out = Module::new();
    for payload in Parser::new(0).parse_all(wasm) {
        match payload? {
            Payload::ImportSection(reader) => {
                let mut imports = ImportSection::new();
                for import in reader.into_imports_with_offsets() {
                    let (_, import) = import?;
                    let TypeRef::Func(ty) = import.ty else {
                        bail!("non-function import {}.{}", import.module, import.name);
                    };
                    let (module, name) = match (import.module, import.name) {
                        ("vm_hooks", "native_keccak256") => ("arbcrypto", "keccak256"),
                        other => other,
                    };
                    imports.import(module, name, EntityType::Function(ty));
                }
                out.section(&imports);
            }
            payload => {
                if let Some((id, range)) = payload.as_section() {
                    out.section(&RawSection {
                        id,
                        data: &wasm[range],
                    });
                }
            }
        }
    }
    Ok(out.finish())
}

/// Validates that the binary speaks only the replay machine's host modules and,
/// unless skipped, carries the imports the machines resolve.
pub fn check_import_table(wasm: &[u8], skip_required_imports: bool) -> Result<()> {
    let mut imports = Vec::new();
    for payload in Parser::new(0).parse_all(wasm) {
        if let Payload::ImportSection(reader) = payload? {
            for import in reader.into_imports_with_offsets() {
                let (_, import) = import?;
                imports.push((import.module.to_owned(), import.name.to_owned()));
            }
        }
    }
    for (module, name) in &imports {
        ensure!(
            ALLOWED_MODULES.contains(&module.as_str()),
            "unexpected host module in import table: {module}.{name}"
        );
    }
    if skip_required_imports {
        return Ok(());
    }
    for expected in REQUIRED_IMPORTS {
        ensure!(
            imports
                .iter()
                .any(|(m, n)| (m.as_str(), n.as_str()) == expected),
            "required import {expected:?} missing (imports: {imports:?})"
        );
    }
    Ok(())
}
