use alloy_primitives::B256;
use arbos::programs::types::ActivationResult;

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
        init_cost_ptr: *mut u16,
        cached_init_cost_ptr: *mut u16,
        stylus_version: u32,
        arbos_version: u64,
        debug: u32,
        codehash: *const u8,
        module_hash_ptr: *mut u8,
        gas_ptr: *mut u64,
        err_buf: *mut u8,
        err_buf_len: u32,
    ) -> u32;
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
    let mut init_cost = 0u16;
    let mut cached_init_cost = 0u16;
    let mut module_hash = [0u8; 32];
    let mut err_buf = [0u8; ERR_BUF_LEN];

    let err_len = unsafe {
        activate_v2(
            wasm.as_ptr(),
            wasm.len() as u32,
            &mut footprint,
            &mut asm_estimate,
            &mut init_cost,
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
        init_gas: init_cost,
        cached_init_gas: cached_init_cost,
        asm_estimate,
        footprint,
    })
}
