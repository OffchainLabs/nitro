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

/// Imports the full replay binary must carry after the rewrite. Partial builds
/// (the MEL0 stand-in, NIT-5889) never recover a signature; they take
/// [`rewrite_host_abi`] instead.
const REQUIRED_IMPORTS: [(&str, &str); 2] =
    [("arbcrypto", "keccak256"), ("arbcrypto", "ecrecovery")];

/// Applies the machine host ABI to the full replay binary: [`rewrite_host_abi`]
/// plus the check that every import the machines resolve is present.
/// Fail-closed: a binary that would misbind under wavm is never returned.
pub fn apply_host_abi(wasm: &[u8]) -> Result<Vec<u8>> {
    let rewritten = rewrite_host_abi(wasm)?;
    check_required_imports(&rewritten)?;
    Ok(rewritten)
}

/// Renames alloy's `vm_hooks.native_keccak256` import (module name hardcoded
/// upstream; signature identical) to `arbcrypto.keccak256`, then checks the
/// binary speaks only the replay machine's host modules.
pub fn rewrite_host_abi(wasm: &[u8]) -> Result<Vec<u8>> {
    let rewritten = rename_keccak_import(wasm)?;
    check_host_modules(&rewritten)?;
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

/// Validates that the binary speaks only the replay machine's host modules and
/// carries the imports the machines resolve.
pub fn check_import_table(wasm: &[u8]) -> Result<()> {
    check_host_modules(wasm)?;
    check_required_imports(wasm)
}

fn imports(wasm: &[u8]) -> Result<Vec<(String, String)>> {
    let mut imports = Vec::new();
    for payload in Parser::new(0).parse_all(wasm) {
        if let Payload::ImportSection(reader) = payload? {
            for import in reader.into_imports_with_offsets() {
                let (_, import) = import?;
                imports.push((import.module.to_owned(), import.name.to_owned()));
            }
        }
    }
    Ok(imports)
}

fn check_host_modules(wasm: &[u8]) -> Result<()> {
    for (module, name) in imports(wasm)? {
        ensure!(
            ALLOWED_MODULES.contains(&module.as_str()),
            "unexpected host module in import table: {module}.{name}"
        );
    }
    Ok(())
}

fn check_required_imports(wasm: &[u8]) -> Result<()> {
    let imports = imports(wasm)?;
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
