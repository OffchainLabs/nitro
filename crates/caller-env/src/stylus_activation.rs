// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Stylus program activation, shared by every environment hosting replay.wasm (wavm's
//! user-host, jit through its bridge, and the SP1 guest). All of them must activate
//! identically, so the logic lives here once, generic over the guest-memory access.

#![allow(clippy::too_many_arguments)]

use arbutil::{Bytes32, format::DebugBytes};
use prover::machine::Module;

use crate::{GuestPtr, MemAccess};

/// The arbos version assumed by the legacy `activate` hostio, predating versioned activation.
const DEFAULT_STYLUS_ARBOS_VERSION: u64 = 31;

/// See [`activate_v2`]; this legacy hostio predates versioned activation.
pub fn activate<M: MemAccess>(
    mem: &mut M,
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
) -> u32 {
    activate_v2(
        mem,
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

/// Instruments and "activates" a user wasm, producing a unique module hash.
///
/// Charges gas via `gas_ptr` and fills the activation outputs on success, returning 0. On
/// failure, writes the error (truncated) into `err_buf`, zeroes the outputs, and returns the
/// error's length.
pub fn activate_v2<M: MemAccess>(
    mem: &mut M,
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
) -> u32 {
    let wasm = mem.read_slice(wasm_ptr, wasm_size as usize);
    let codehash = &Bytes32::from(mem.read_fixed(codehash));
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
            mem.write_slice(module_hash_ptr, module.hash().as_slice());
            0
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
            mem.write_slice(module_hash_ptr, Bytes32::default().as_slice());
            err_bytes.len() as u32
        }
    }
}

#[cfg(feature = "wasmer_traits")]
pub mod host {
    use crate::GuestPtr;

    host_fn!(fn activate(a: GuestPtr, b: u32, c: GuestPtr, d: GuestPtr, e: GuestPtr, f: GuestPtr,
        g: u16, h: u32, i: GuestPtr, j: GuestPtr, k: GuestPtr, l: GuestPtr, m: u32) -> u32);
    host_fn!(fn activate_v2(a: GuestPtr, b: u32, c: GuestPtr, d: GuestPtr, e: GuestPtr,
        f: GuestPtr, g: u16, h: u64, i: u32, j: GuestPtr, k: GuestPtr, l: GuestPtr,
        m: GuestPtr, n: u32) -> u32);
}
