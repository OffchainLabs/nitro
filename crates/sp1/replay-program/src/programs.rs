// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! SP1's share of the `programs` host API. Activation is validator-independent and lives in
//! `caller_env::stylus_activation`; preparation is per-validator policy and is answered here.

#![allow(clippy::too_many_arguments)]

use caller_env::GuestPtr;
use wasmer::FunctionEnvMut;

use crate::{Escape, MaybeEscape, host_env::HostEnv};

/// Whether the program must be prepared (compiled to the native target) before it can start.
/// On SP1 every program arrives precompiled in the validation input, so the answer is never.
pub fn program_requires_prepare(
    _env: FunctionEnvMut<HostEnv>,
    _module_hash_ptr: GuestPtr,
) -> Result<u32, Escape> {
    Ok(0)
}

/// See [`program_requires_prepare`]: preparation is a no-op on SP1.
pub fn program_prepare(
    _env: FunctionEnvMut<HostEnv>,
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
