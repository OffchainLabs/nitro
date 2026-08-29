// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The caller-relative memory hostios the WAVM library modules expect.
//!
//! `user_host.wasm` reaches its caller's memory through four imports —
//! `env.wavm_caller_{load8,load32,store8,store32}`. In the proof machine these
//! compile to `CallerModuleInternalCall`, so they resolve against whichever
//! module called the current frame rather than against user_host itself
//! (`prover::host::Hostio::body`, `prover::machine::Machine::step_n`).
//!
//! Wasmer has no such notion, so jit tracks the caller explicitly: whoever
//! invokes a `user_host` export first records the memory that export should
//! see. `caller_env::static_caller::StaticMem` inside user_host then walks that
//! memory a word at a time, which makes these four the hottest functions on the
//! path.

use eyre::{Result, bail};
use wasmer::{Exports, Function, FunctionEnv, FunctionEnvMut, Memory, RuntimeError, StoreMut};

/// Host state for the store that owns `user_host.wasm`.
#[derive(Default)]
pub struct WavmEnv {
    /// Memory of the module currently calling into `user_host`.
    caller: Option<Memory>,
}

impl WavmEnv {
    /// Records the memory that caller-relative hostios should address.
    ///
    /// Returns the previous caller so the invoker can restore it, which is how
    /// nesting is handled once Stylus programs can call into one another.
    pub fn set_caller(&mut self, memory: Option<Memory>) -> Option<Memory> {
        std::mem::replace(&mut self.caller, memory)
    }

    fn caller(&self) -> Result<&Memory> {
        match &self.caller {
            Some(memory) => Ok(memory),
            // A library module reached a caller-relative hostio with no caller
            // established. That is a wiring bug in jit, not something a guest
            // can provoke.
            None => bail!("caller-relative hostio invoked with no caller"),
        }
    }
}

/// Reads `len` bytes at `ptr` from the caller's memory, bounds-checked.
fn read(env: &mut FunctionEnvMut<WavmEnv>, ptr: u32, buf: &mut [u8]) -> Result<(), RuntimeError> {
    let (data, store) = env.data_and_store_mut();
    let memory = data.caller().map_err(err)?.clone();
    memory
        .view(&store)
        .read(ptr.into(), buf)
        .map_err(|e| RuntimeError::new(format!("wavm_caller read at {ptr}: {e}")))
}

/// Writes `buf` at `ptr` into the caller's memory, bounds-checked.
fn write(env: &mut FunctionEnvMut<WavmEnv>, ptr: u32, buf: &[u8]) -> Result<(), RuntimeError> {
    let (data, store) = env.data_and_store_mut();
    let memory = data.caller().map_err(err)?.clone();
    memory
        .view(&store)
        .write(ptr.into(), buf)
        .map_err(|e| RuntimeError::new(format!("wavm_caller write at {ptr}: {e}")))
}

fn err(e: eyre::Report) -> RuntimeError {
    RuntimeError::new(e.to_string())
}

fn caller_load8(mut env: FunctionEnvMut<WavmEnv>, ptr: u32) -> Result<u32, RuntimeError> {
    let mut buf = [0u8; 1];
    read(&mut env, ptr, &mut buf)?;
    Ok(buf[0].into())
}

fn caller_load32(mut env: FunctionEnvMut<WavmEnv>, ptr: u32) -> Result<u32, RuntimeError> {
    let mut buf = [0u8; 4];
    read(&mut env, ptr, &mut buf)?;
    Ok(u32::from_le_bytes(buf))
}

fn caller_store8(
    mut env: FunctionEnvMut<WavmEnv>,
    ptr: u32,
    value: u32,
) -> Result<(), RuntimeError> {
    write(&mut env, ptr, &[value as u8])
}

fn caller_store32(
    mut env: FunctionEnvMut<WavmEnv>,
    ptr: u32,
    value: u32,
) -> Result<(), RuntimeError> {
    write(&mut env, ptr, &value.to_le_bytes())
}

/// Builds the `env` namespace that `user_host.wasm` imports.
pub fn exports(store: &mut StoreMut, env: &FunctionEnv<WavmEnv>) -> Exports {
    let mut ns = Exports::new();
    ns.insert(
        "wavm_caller_load8",
        Function::new_typed_with_env(store, env, caller_load8),
    );
    ns.insert(
        "wavm_caller_load32",
        Function::new_typed_with_env(store, env, caller_load32),
    );
    ns.insert(
        "wavm_caller_store8",
        Function::new_typed_with_env(store, env, caller_store8),
    );
    ns.insert(
        "wavm_caller_store32",
        Function::new_typed_with_env(store, env, caller_store32),
    );
    ns
}
