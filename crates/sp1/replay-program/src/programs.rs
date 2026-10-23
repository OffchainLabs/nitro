// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

#![allow(clippy::too_many_arguments)]

use arbutil::{Bytes32, format::DebugBytes};
use caller_env::{GuestPtr, MemAccess};
use prover::machine::Module;
use wasmer::FunctionEnvMut;

use crate::{
    Escape, MaybeEscape,
    host_env::{HostEnv, sp1_env},
};

/// The arbos version assumed by the legacy `activate` hostio, predating versioned activation.
const DEFAULT_STYLUS_ARBOS_VERSION: u64 = 31;

/// Whether the program must be prepared (compiled to the native target) before it can start.
/// On SP1 every program arrives precompiled in the validation input, so the answer is never.
pub fn program_requires_prepare(
    mut _env: FunctionEnvMut<HostEnv>,
    _module_hash_ptr: GuestPtr,
) -> Result<u32, Escape> {
    Ok(0)
}

/// See [`program_requires_prepare`]: preparation is a no-op on SP1.
pub fn program_prepare(
    mut _env: FunctionEnvMut<HostEnv>,
    _wasm_ptr: GuestPtr,
    _wasm_size: u64,
    _module_hash_ptr: GuestPtr,
    _code_hash_ptr: GuestPtr,
    _max_wasm_size: u32,
    _page_limit: u32,
    _debug_mode: u32,
    _stylus_version: u32,
) -> MaybeEscape {
    Ok(())
}

pub fn activate(
    ctx: FunctionEnvMut<HostEnv>,
    wasm_ptr: GuestPtr,
    wasm_size: u32,
    pages_ptr: GuestPtr,
    asm_estimate_ptr: GuestPtr,
    init_cost_ptr: GuestPtr,
    cached_init_cost_ptr: GuestPtr,
    stylus_version: u16,
    debug: u32,
    codehash: GuestPtr,
    module_hash_ptr: GuestPtr,
    gas_ptr: GuestPtr,
    err_buf: GuestPtr,
    err_buf_len: u32,
) -> Result<u32, Escape> {
    activate_v2(
        ctx,
        wasm_ptr,
        wasm_size,
        pages_ptr,
        asm_estimate_ptr,
        init_cost_ptr,
        cached_init_cost_ptr,
        stylus_version,
        DEFAULT_STYLUS_ARBOS_VERSION,
        debug,
        codehash,
        module_hash_ptr,
        gas_ptr,
        err_buf,
        err_buf_len,
    )
}

/// Activates a stylus program: validates and instruments the user wasm, charging `gas_ptr`.
/// On success returns 0 and fills the activation outputs; on failure returns the error's
/// length, written into `err_buf`.
pub fn activate_v2(
    mut ctx: FunctionEnvMut<HostEnv>,
    wasm_ptr: GuestPtr,
    wasm_size: u32,
    pages_ptr: GuestPtr,
    asm_estimate_ptr: GuestPtr,
    init_cost_ptr: GuestPtr,
    cached_init_cost_ptr: GuestPtr,
    stylus_version: u16,
    arbos_version_for_activation: u64,
    debug: u32,
    codehash: GuestPtr,
    module_hash_ptr: GuestPtr,
    gas_ptr: GuestPtr,
    err_buf: GuestPtr,
    err_buf_len: u32,
) -> Result<u32, Escape> {
    let (mut mem, _) = sp1_env(&mut ctx);
    let wasm = mem.read_slice(wasm_ptr, wasm_size as usize);
    let codehash = &mem.read_bytes32(codehash);
    let debug = debug != 0;

    let page_limit = mem.read_u16(pages_ptr);
    let gas_left = &mut mem.read_u64(gas_ptr);
    match Module::activate(
        &wasm,
        codehash,
        stylus_version,
        arbos_version_for_activation,
        page_limit,
        debug,
        gas_left,
        0,
    ) {
        Ok((module, data)) => {
            mem.write_u64(gas_ptr, *gas_left);
            mem.write_u16(pages_ptr, data.footprint);
            mem.write_u32(asm_estimate_ptr, data.asm_estimate);
            mem.write_u16(init_cost_ptr, data.init_cost);
            mem.write_u16(cached_init_cost_ptr, data.cached_init_cost);
            mem.write_bytes32(module_hash_ptr, module.hash());
            Ok(0)
        }
        Err(error) => {
            let mut err_bytes = error.wrap_err("failed to activate").debug_bytes();
            err_bytes.truncate(err_buf_len as usize);
            mem.write_slice(err_buf, &err_bytes);
            mem.write_u64(gas_ptr, 0);
            mem.write_u16(pages_ptr, 0);
            mem.write_u32(asm_estimate_ptr, 0);
            mem.write_u16(init_cost_ptr, 0);
            mem.write_u16(cached_init_cost_ptr, 0);
            mem.write_bytes32(module_hash_ptr, Bytes32::default());
            Ok(err_bytes.len() as u32)
        }
    }
}
