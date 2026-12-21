// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! SP1's share of the `programs` host API. Activation is validator-independent and lives in
//! `caller_env::stylus_activation`; preparation is per-validator policy and is answered here,
//! as is launching: `new_program` parks a program in its coroutine on the env's stack, where
//! the driving hostios below find it.

#![allow(clippy::too_many_arguments)]

use arbutil::{
    evm::{EvmData, api::Gas},
    heapify,
};
use caller_env::{
    GuestPtr, MemAccess,
    wasmer_traits::{HasMemory, WasmerMem},
};
use eyre::eyre;
use prover::programs::config::{CompileConfig, StylusConfig};
use wasmer::FunctionEnvMut;

use crate::{
    Escape, MaybeEscape,
    host_env::HostEnv,
    stylus::{EvmResponse, StylusCoroutine},
};

struct ProgramConfig {
    compile: CompileConfig,
    stylus: StylusConfig,
}

fn memory_and_env<'a>(
    ctx: &'a mut FunctionEnvMut<'_, HostEnv>,
) -> (WasmerMem<'a>, &'a mut HostEnv) {
    let (data, store) = ctx.data_and_store_mut();
    (WasmerMem::new(data.memory(), store), data)
}

/// Boxes a program's configuration, returning the handle replay.wasm later passes to
/// [`new_program`].
pub fn create_stylus_config(
    _ctx: FunctionEnvMut<HostEnv>,
    version: u32,
    max_depth: u32,
    ink_price: u32,
    debug: u32,
) -> Result<u64, Escape> {
    let version = u16::try_from(version)
        .map_err(|_| eyre!("stylus version {version} does not fit in a u16"))?;
    let config = ProgramConfig {
        compile: CompileConfig::version(version, debug != 0),
        stylus: StylusConfig::new(version, max_depth, ink_price),
    };
    Ok(heapify(config) as u64)
}

/// Boxes a call's [`EvmData`], returning the handle replay.wasm later passes to
/// [`new_program`].
pub fn create_evm_data_v3(
    mut ctx: FunctionEnvMut<HostEnv>,
    arbos_version: u64,
    block_basefee_ptr: GuestPtr,
    chainid: u64,
    block_coinbase_ptr: GuestPtr,
    block_gas_limit: u64,
    block_number: u64,
    block_timestamp: u64,
    contract_address_ptr: GuestPtr,
    module_hash_ptr: GuestPtr,
    msg_sender_ptr: GuestPtr,
    msg_value_ptr: GuestPtr,
    tx_gas_price_ptr: GuestPtr,
    tx_origin_ptr: GuestPtr,
    cached: u32,
    reentrant: u32,
    storage_cache_limit: u32,
) -> u64 {
    let (memory, _) = memory_and_env(&mut ctx);
    let evm_data = EvmData {
        arbos_version,
        block_basefee: memory.read_bytes32(block_basefee_ptr),
        cached: cached != 0,
        chainid,
        block_coinbase: memory.read_bytes20(block_coinbase_ptr),
        block_gas_limit,
        block_number,
        block_timestamp,
        contract_address: memory.read_bytes20(contract_address_ptr),
        module_hash: memory.read_bytes32(module_hash_ptr),
        msg_sender: memory.read_bytes20(msg_sender_ptr),
        msg_value: memory.read_bytes32(msg_value_ptr),
        tx_gas_price: memory.read_bytes32(tx_gas_price_ptr),
        tx_origin: memory.read_bytes20(tx_origin_ptr),
        reentrant,
        return_data_len: 0,
        storage_cache_limit,
        tracing: false,
    };
    heapify(evm_data) as u64
}

/// Launches a stylus program: looks its compiled artifact up in the validation input,
/// parks it in a coroutine funded with `gas`, and returns the module id by which the
/// driving hostios will name it. Nothing executes until `start_program`.
pub fn new_program(
    mut ctx: FunctionEnvMut<HostEnv>,
    module_hash_ptr: GuestPtr,
    calldata_ptr: GuestPtr,
    calldata_size: u32,
    config_handle: u64,
    evm_data_handle: u64,
    gas: u64,
) -> Result<u32, Escape> {
    let (memory, env) = memory_and_env(&mut ctx);
    let module_hash = memory.read_bytes32(module_hash_ptr);
    let calldata = memory.read_slice(calldata_ptr, calldata_size as usize);
    // SAFETY: both handles were minted by this module (`create_stylus_config` and
    // `create_evm_data_v3`), and replay.wasm hands each back exactly once.
    let config = unsafe { *Box::from_raw(config_handle as *mut ProgramConfig) };
    let evm_data = unsafe { *Box::from_raw(evm_data_handle as *mut EvmData) };

    let wasmu = env
        .module_asm(&module_hash)
        .ok_or_else(|| eyre!("no compiled artifact for module {module_hash} in the input"))?;

    // SAFETY: the artifact comes from the validation input, the same trusted source the
    // block's messages and preimages do.
    let program = unsafe {
        StylusCoroutine::new(
            wasmu,
            calldata,
            config.compile,
            config.stylus,
            evm_data,
            gas,
        )
    };
    Ok(env.push_program(program))
}

/// Retires the last-launched program once its call completes.
pub fn pop(mut ctx: FunctionEnvMut<HostEnv>) {
    ctx.data_mut().pop_program();
}

/// Runs the program `module` names until it makes its first request, and names that request.
pub fn start_program(mut ctx: FunctionEnvMut<HostEnv>, module: u32) -> u32 {
    ctx.data_mut().start_program(module)
}

/// Answers the pending request and runs the program on to its next one, which is named by
/// the id returned here.
pub fn send_response(mut ctx: FunctionEnvMut<HostEnv>, request_id: u32) -> u32 {
    ctx.data_mut().answer_last_program(request_id)
}

/// The pending request's type, writing its length to `len_ptr`. A type below
/// `EVM_API_METHOD_REQ_OFFSET` is not an EVM API call but the program's own result, which is
/// how replay's loop learns the program is done.
pub fn get_request(mut ctx: FunctionEnvMut<HostEnv>, request_id: u32, len_ptr: GuestPtr) -> u32 {
    let (mut memory, env) = memory_and_env(&mut ctx);
    let request = env.last_request(request_id);
    let len = u32::try_from(request.req_data.len()).expect("a request fits in guest memory");
    memory.write_u32(len_ptr, len);
    request.req_type
}

/// Copies the pending request's data to `data_ptr`, which replay sized from [`get_request`].
pub fn get_request_data(mut ctx: FunctionEnvMut<HostEnv>, request_id: u32, data_ptr: GuestPtr) {
    let (mut memory, env) = memory_and_env(&mut ctx);
    memory.write_slice(data_ptr, &env.last_request(request_id).req_data);
}

/// Stores replay's answer to the pending request, which [`send_response`] then delivers.
pub fn set_response(
    mut ctx: FunctionEnvMut<HostEnv>,
    request_id: u32,
    gas: u64,
    result_ptr: GuestPtr,
    result_len: u32,
    raw_data_ptr: GuestPtr,
    raw_data_len: u32,
) {
    let (memory, env) = memory_and_env(&mut ctx);
    let result = memory.read_slice(result_ptr, result_len as usize);
    let raw_data = memory.read_slice(raw_data_ptr, raw_data_len as usize);
    env.set_response(
        request_id,
        EvmResponse {
            result,
            raw_data,
            cost: Gas(gas),
        },
    );
}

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
