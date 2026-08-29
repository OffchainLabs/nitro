// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Launching a Stylus program directly, without the `replay.wasm` machine
//! around it.
//!
//! The `programs` hostios that used to live here are gone: jit now runs the
//! machine's own `user_host.wasm` for those, so reimplementing them would be
//! the version skew this crate exists to avoid. What is left is the plain
//! launcher — enter a program, read the request it produced, pop it — which
//! `crates/tools/stylus_benchmark` drives to time a program and read back the
//! ink it spent.

use std::sync::Arc;

use arbutil::evm::{EvmData, api::Gas};
use eyre::eyre;
use prover::programs::prelude::{StylusConfig, *};

use crate::{
    machine::{Escape, MaybeEscape, WasmEnv},
    stylus_backend::{MessageFromCothread, exec_wasm},
};

pub fn launch_program_thread(
    exec: &mut WasmEnv,
    module: Arc<[u8]>,
    calldata: Vec<u8>,
    config: JitConfig,
    evm_data: EvmData,
    gas: u64,
) -> Result<u32, Escape> {
    // buy ink
    let pricing = config.stylus.pricing;
    let ink = pricing.gas_to_ink(Gas(gas));

    let cothread = exec_wasm(
        module,
        calldata,
        config.compile,
        config.stylus,
        evm_data,
        ink,
    )
    .unwrap();

    exec.threads.push(cothread);

    Ok(exec.threads.len() as u32)
}

pub fn start_program_with_wasm_env(exec: &mut WasmEnv, module: u32) -> Result<u32, Escape> {
    if exec.threads.len() as u32 != module || module == 0 {
        return Escape::hostio(format!(
            "got request for thread {module} but len is {}",
            exec.threads.len()
        ));
    }
    let thread = exec.threads.last_mut().unwrap();
    thread.wait_next_message()?;
    let msg = thread.last_message()?;
    Ok(msg.1)
}

pub fn get_last_msg(exec: &mut WasmEnv, id: u32) -> Result<MessageFromCothread, Escape> {
    let thread = exec.threads.last_mut().unwrap();
    let msg = thread.last_message()?;
    if msg.1 != id {
        return Escape::hostio("get_request id doesn't match");
    };
    Ok(msg.0)
}

pub fn set_response_with_wasm_env(
    exec: &mut WasmEnv,
    id: u32,
    gas: u64,
    result: Vec<u8>,
    raw_data: Vec<u8>,
) -> MaybeEscape {
    let thread = exec.threads.last_mut().unwrap();
    thread.set_response(id, result, raw_data, Gas(gas))
}

pub fn pop_with_wasm_env(exec: &mut WasmEnv) -> MaybeEscape {
    match exec.threads.pop() {
        None => Err(Escape::Child(eyre!("no child"))),
        Some(mut thread) => thread.wait_done(),
    }
}

pub struct JitConfig {
    pub stylus: StylusConfig,
    pub compile: CompileConfig,
}
