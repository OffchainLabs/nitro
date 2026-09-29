use alloy_primitives::B256;
use arbos::programs::types::{ActivationResult, EvmData, ProgParams};
use eyre::eyre;
use nitro_arbutil::{
    evm::{
        api::{EVM_API_METHOD_REQ_OFFSET, EvmApiMethod, Gas},
        user::{UserOutcome, UserOutcomeKind},
    },
    format::Utf8OrHex,
};

use crate::error::StylusError;

/// Error-buffer capacity handed to the host.
const ERR_BUF_LEN: usize = 1024;

#[link(wasm_import_module = "programs")]
unsafe extern "C" {
    /// Activates a user program in the runner.
    ///
    /// `pages_ptr` (u16) carries the page limit in and the footprint out; `gas_ptr`
    /// (u64) carries the gas budget in and the remainder out. On failure the host
    /// writes the rendered error into `err_buf` (truncated to `err_buf_len`) and
    /// returns its length; a return of 0 means success.
    fn activate_v2(
        wasm_ptr: *const u8,
        wasm_size: u32,
        pages_ptr: *mut u16,
        asm_estimate_ptr: *mut u32,
        init_gas_ptr: *mut u16,
        cached_init_gas_ptr: *mut u16,
        stylus_version: u32,
        arbos_version: u64,
        debug: u32,
        codehash: *const u8,
        module_hash_ptr: *mut u8,
        gas_ptr: *mut u64,
        err_buf: *mut u8,
        err_buf_len: u32,
    ) -> u32;

    /// Asks the runner whether `program_prepare` is needed for this module; nonzero means yes.
    pub fn program_requires_prepare(module_hash_ptr: *const u8) -> u32;

    /// Hands the runner the program's wasm so it can compile it for its targets; a no-op today.
    pub fn program_prepare(
        wasm_ptr: *const u8,
        wasm_size: u64,
        module_hash_ptr: *const u8,
        codehash_ptr: *const u8,
        max_wasm_size: u32,
        page_limit: u32,
        debug: u32,
        stylus_version: u32,
    );

    /// Builds the runner-side `StylusConfig`; returns the handle `new_program` consumes.
    pub fn create_stylus_config(version: u32, max_depth: u32, ink_price: u32, debug: u32) -> u64;

    /// Builds the runner-side `EvmData`; returns the handle `new_program` consumes.
    pub fn create_evm_data_v3(
        arbos_version: u64,
        block_basefee_ptr: *const u8,
        chainid: u64,
        block_coinbase_ptr: *const u8,
        block_gas_limit: u64,
        block_number: u64,
        block_timestamp: u64,
        contract_address_ptr: *const u8,
        module_hash_ptr: *const u8,
        msg_sender_ptr: *const u8,
        msg_value_ptr: *const u8,
        tx_gas_price_ptr: *const u8,
        tx_origin_ptr: *const u8,
        cached: u32,
        reentrant: u32,
        storage_cache_limit: u32,
    ) -> u64;

    /// Links an activated program in the runner; consumes both handles, returns the module index.
    pub fn new_program(
        module_hash_ptr: *const u8,
        calldata_ptr: *const u8,
        calldata_size: u32,
        config: u64,
        evm_data: u64,
        gas: u64,
    ) -> u32;

    /// Runs the linked program up to its first request; returns the request id.
    pub fn start_program(module: u32) -> u32;

    /// Returns the type of request `id`; writes its payload length through `len_ptr`.
    pub fn get_request(id: u32, len_ptr: *mut u32) -> u32;

    /// Copies the payload of request `id` into `data_ptr`; one-shot.
    pub fn get_request_data(id: u32, data_ptr: *mut u8);

    /// Stores the reply to request `id`: gas cost, result and raw data. Must precede
    /// `send_response`.
    pub fn set_response(
        id: u32,
        gas: u64,
        result_ptr: *const u8,
        result_len: u32,
        raw_data_ptr: *const u8,
        raw_data_len: u32,
    );

    /// Sends the stored reply to request `id` and resumes the program; returns the next request id.
    pub fn send_response(id: u32) -> u32;

    /// Unlinks the current program.
    pub fn pop();
}

/// Activate a Stylus program through the runner.
///
/// `wasm` must be the decompressed WASM bytes (call `decompress_wasm` first).
/// `gas` is decremented by the activation cost.
pub fn activate_program(
    wasm: &[u8],
    codehash: &[u8; 32],
    stylus_version: u16,
    arbos_version: u64,
    page_limit: u16,
    debug: bool,
    gas: &mut u64,
) -> Result<ActivationResult, StylusError> {
    let mut footprint = page_limit;
    let mut asm_estimate = 0u32;
    let mut init_gas = 0u16;
    let mut cached_init_gas = 0u16;
    let mut module_hash = [0u8; 32];
    let mut err_buf = [0u8; ERR_BUF_LEN];

    let err_len = unsafe {
        activate_v2(
            wasm.as_ptr(),
            wasm.len() as u32,
            &mut footprint,
            &mut asm_estimate,
            &mut init_gas,
            &mut cached_init_gas,
            u32::from(stylus_version),
            arbos_version,
            u32::from(debug),
            codehash.as_ptr(),
            module_hash.as_mut_ptr(),
            gas,
            err_buf.as_mut_ptr(),
            err_buf.len() as u32,
        )
    };
    if err_len != 0 {
        let err = &err_buf[..(err_len as usize).min(ERR_BUF_LEN)];
        return Err(StylusError::Activation(
            String::from_utf8_lossy(err).into_owned(),
        ));
    }

    Ok(ActivationResult {
        module_hash: B256::from(module_hash),
        init_gas,
        cached_init_gas,
        asm_estimate,
        footprint,
    })
}

/// Port of `handleProgramPrepare`: `wasm` runs only when the runner asks for the program.
pub fn prepare_program(
    module_hash: &[u8; 32],
    codehash: &[u8; 32],
    max_wasm_size: u32,
    page_limit: u16,
    debug: bool,
    stylus_version: u16,
    wasm: impl FnOnce() -> Vec<u8>,
) {
    if unsafe { program_requires_prepare(module_hash.as_ptr()) } == 0 {
        return;
    }
    let wasm = wasm();
    unsafe {
        program_prepare(
            wasm.as_ptr(),
            wasm.len() as u64,
            module_hash.as_ptr(),
            codehash.as_ptr(),
            max_wasm_size,
            u32::from(page_limit),
            u32::from(debug),
            u32::from(stylus_version),
        )
    }
}

/// Port of `ProgParams.createHandler`.
fn create_config_handler(params: &ProgParams) -> u64 {
    unsafe {
        create_stylus_config(
            u32::from(params.version),
            params.max_depth,
            params.ink_price,
            u32::from(params.debug_mode),
        )
    }
}

/// Port of `EvmData.createHandler`.
fn create_data_handler(evm_data: &EvmData) -> u64 {
    unsafe {
        create_evm_data_v3(
            evm_data.arbos_version,
            evm_data.block_basefee.as_ptr(),
            evm_data.chain_id,
            evm_data.block_coinbase.as_ptr(),
            evm_data.block_gas_limit,
            evm_data.block_number,
            evm_data.block_timestamp,
            evm_data.contract_address.as_ptr(),
            evm_data.module_hash.as_ptr(),
            evm_data.msg_sender.as_ptr(),
            evm_data.msg_value.as_ptr(),
            evm_data.tx_gas_price.as_ptr(),
            evm_data.tx_origin.as_ptr(),
            u32::from(evm_data.cached),
            evm_data.reentrant,
            evm_data.storage_cache_limit,
        )
    }
}

/// Port of `userStatus.toResult`.
fn to_result(status: UserOutcomeKind, data: &[u8]) -> UserOutcome {
    match status {
        UserOutcomeKind::Success => UserOutcome::Success(data.to_vec()),
        UserOutcomeKind::Revert => UserOutcome::Revert(data.to_vec()),
        UserOutcomeKind::Failure => UserOutcome::Failure(eyre!(String::from_utf8_or_hex(data))),
        UserOutcomeKind::OutOfInk => UserOutcome::OutOfInk,
        UserOutcomeKind::OutOfStack => UserOutcome::OutOfStack,
        UserOutcomeKind::NativeStackOverflow => UserOutcome::NativeStackOverflow,
        UserOutcomeKind::StorageCacheLimitExceeded => UserOutcome::StorageCacheLimitExceeded,
        UserOutcomeKind::SystemError => {
            UserOutcome::SystemError(eyre!(String::from_utf8_or_hex(data)))
        }
    }
}

/// A request handler's answer: what `set_response` sends back to the program.
pub struct Response {
    pub result: Vec<u8>,
    pub raw_data: Vec<u8>,
    pub cost: Gas,
}

/// Port of `CallProgramLoop`: links and runs an activated program, answering its requests
/// through `handler`. Returns the gas left and the program's outcome.
pub fn call_program_loop(
    module_hash: &[u8; 32],
    calldata: &[u8],
    gas: u64,
    evm_data: &EvmData,
    params: &ProgParams,
    mut handler: impl FnMut(EvmApiMethod, &[u8]) -> Response,
) -> (Gas, UserOutcome) {
    let config_handler = create_config_handler(params);
    let data_handler = create_data_handler(evm_data);
    let module = unsafe {
        new_program(
            module_hash.as_ptr(),
            calldata.as_ptr(),
            calldata.len() as u32,
            config_handler,
            data_handler,
            gas,
        )
    };
    let mut req_id = unsafe { start_program(module) };
    loop {
        let mut req_len = 0u32;
        let req_type = unsafe { get_request(req_id, &mut req_len) };
        let mut req_data = vec![0u8; req_len as usize];
        unsafe { get_request_data(req_id, req_data.as_mut_ptr()) };
        if req_type < EVM_API_METHOD_REQ_OFFSET {
            unsafe { pop() };
            let status = UserOutcomeKind::try_from(req_type as u8).expect("bad program status");
            let (gas_left, outs) = req_data.split_first_chunk::<8>().expect("short done frame");
            let outcome = to_result(status, outs);
            if let UserOutcome::SystemError(err) = &outcome {
                panic!(
                    "Stylus system error not resolved (module={}, status={}): {err}",
                    B256::from(*module_hash),
                    u8::from(status)
                );
            }
            if params.debug_mode
                && let UserOutcome::Failure(err) = &outcome
            {
                tracing::warn!(
                    target: "stylus",
                    module = %B256::from(*module_hash),
                    "program failure: {err}"
                );
            }
            return (Gas(u64::from_be_bytes(*gas_left)), outcome);
        }
        let method = EvmApiMethod::try_from(req_type - EVM_API_METHOD_REQ_OFFSET)
            .expect("unsupported request type");
        let response = handler(method, &req_data);
        unsafe {
            set_response(
                req_id,
                response.cost.0,
                response.result.as_ptr(),
                response.result.len() as u32,
                response.raw_data.as_ptr(),
                response.raw_data.len() as u32,
            );
            req_id = send_response(req_id);
        }
    }
}
