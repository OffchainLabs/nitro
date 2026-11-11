// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The host API stylus user programs run against, inherited from [`UserHost`]'s default
//! methods: each hostio below is a thin wasmer wrapper delegating to the trait, so SP1
//! shares the semantics (and pricing) already exercised by wavm's user-host and jit.

#![allow(clippy::too_many_arguments)]

use std::{
    borrow::Cow,
    fmt::Display,
    mem::{self, MaybeUninit},
};

use arbutil::{
    benchmark::Benchmark,
    evm::{
        EvmData,
        api::{Gas, Ink, VecReader},
        req::EvmApiRequestor,
        user::UserOutcomeKind,
    },
};
use caller_env::GuestPtr;
use prover::value::Value;
use user_host_trait::UserHost;
use wasmer::{Function, FunctionEnv, FunctionEnvMut, Imports, MemoryAccessError, Store};

use super::{InstanceView, ReplayRequestor, StylusEnv};
use crate::{Escape, MaybeEscape};

type WasmEnvMut<'a> = FunctionEnvMut<'a, StylusEnv>;

impl UserHost<VecReader> for InstanceView<'_> {
    type Err = Escape;
    type MemoryErr = MemoryAccessError;
    type A = EvmApiRequestor<VecReader, ReplayRequestor>;

    fn args(&self) -> Cow<'_, [u8]> {
        Cow::Borrowed(&self.args)
    }

    fn outs(&self) -> Cow<'_, [u8]> {
        Cow::Borrowed(&self.outs)
    }

    fn set_outs(&mut self, outs: Vec<u8>) {
        self.outs = outs;
    }

    fn evm_api(&mut self) -> &mut Self::A {
        self.evm_api
            .as_mut()
            .expect("evm_api is created on the coroutine's first resume")
    }

    fn evm_data(&self) -> &EvmData {
        &self.evm_data
    }

    fn benchmark(&mut self) -> &mut Benchmark {
        &mut self.benchmark
    }

    fn evm_return_data_len(&mut self) -> &mut u32 {
        &mut self.evm_data.return_data_len
    }

    fn read_slice(&self, ptr: GuestPtr, len: u32) -> Result<Vec<u8>, Self::MemoryErr> {
        let view = self.view();
        // Bounds-check before reserving: `len` is guest-controlled, and reserving first would
        // let a program demand gigabytes of heap for a read that must fail anyway.
        if u64::from(ptr).saturating_add(u64::from(len)) > view.data_size() {
            return Err(MemoryAccessError::HeapOutOfBounds);
        }

        let len = len as usize;
        let mut data: Vec<MaybeUninit<u8>> = Vec::with_capacity(len);
        // SAFETY: read_uninit fills all available space
        unsafe {
            data.set_len(len);
            view.read_uninit(ptr.into(), &mut data)?;
            Ok(mem::transmute::<Vec<MaybeUninit<u8>>, Vec<u8>>(data))
        }
    }

    fn read_fixed<const N: usize>(&self, ptr: GuestPtr) -> Result<[u8; N], Self::MemoryErr> {
        let mut data = [MaybeUninit::uninit(); N];
        self.view().read_uninit(ptr.into(), &mut data)?;
        Ok(data.map(|byte| unsafe { byte.assume_init() }))
    }

    fn write_u32(&mut self, ptr: GuestPtr, x: u32) -> Result<(), Self::MemoryErr> {
        self.write_slice(ptr, &x.to_le_bytes())
    }

    fn write_slice(&self, ptr: GuestPtr, src: &[u8]) -> Result<(), Self::MemoryErr> {
        self.view().write(ptr.into(), src)
    }

    fn say<D: Display>(&self, text: D) {
        println!("Stylus says: {text}");
    }

    fn trace(&mut self, _name: &str, _args: &[u8], _outs: &[u8], _end_ink: Ink) {
        unreachable!("hostio tracing is not supported on SP1")
    }
}

macro_rules! hostio {
    ($env:expr_2021, $($func:tt)*) => {
        InstanceView::current(&mut $env).$($func)*
    };
}

/// Declares the plain wrappers: each is a wasmer host function delegating to the `UserHost`
/// method of the same name, returning `MaybeEscape` or `Result<$ret, Escape>`. Hostios that
/// adapt an argument or result are written out by hand below the table.
macro_rules! hostios {
    () => {};
    (fn $name:ident($($arg:ident: $ty:ty),*); $($rest:tt)*) => {
        fn $name(mut env: WasmEnvMut, $($arg: $ty),*) -> MaybeEscape {
            hostio!(env, $name($($arg),*))
        }
        hostios! { $($rest)* }
    };
    (fn $name:ident($($arg:ident: $ty:ty),*) -> $ret:ty; $($rest:tt)*) => {
        fn $name(mut env: WasmEnvMut, $($arg: $ty),*) -> Result<$ret, Escape> {
            hostio!(env, $name($($arg),*))
        }
        hostios! { $($rest)* }
    };
}

hostios! {
    fn read_args(ptr: GuestPtr);
    fn write_result(ptr: GuestPtr, len: u32);
    fn storage_load_bytes32(key: GuestPtr, dest: GuestPtr);
    fn storage_cache_bytes32(key: GuestPtr, value: GuestPtr);
    fn transient_load_bytes32(key: GuestPtr, dest: GuestPtr);
    fn transient_store_bytes32(key: GuestPtr, value: GuestPtr);
    fn create1(code: GuestPtr, code_len: u32, endowment: GuestPtr, contract: GuestPtr, revert_len: GuestPtr);
    fn create2(code: GuestPtr, code_len: u32, endowment: GuestPtr, salt: GuestPtr, contract: GuestPtr, revert_len: GuestPtr);
    fn read_return_data(dest: GuestPtr, offset: u32, size: u32) -> u32;
    fn return_data_size() -> u32;
    fn emit_log(data: GuestPtr, len: u32, topics: u32);
    fn account_balance(address: GuestPtr, ptr: GuestPtr);
    fn account_code(address: GuestPtr, offset: u32, size: u32, code: GuestPtr) -> u32;
    fn account_code_size(address: GuestPtr) -> u32;
    fn account_codehash(address: GuestPtr, ptr: GuestPtr);
    fn block_basefee(ptr: GuestPtr);
    fn block_coinbase(ptr: GuestPtr);
    fn block_gas_limit() -> u64;
    fn block_number() -> u64;
    fn block_timestamp() -> u64;
    fn chainid() -> u64;
    fn contract_address(ptr: GuestPtr);
    fn math_div(value: GuestPtr, divisor: GuestPtr);
    fn math_mod(value: GuestPtr, modulus: GuestPtr);
    fn math_pow(value: GuestPtr, exponent: GuestPtr);
    fn math_add_mod(value: GuestPtr, addend: GuestPtr, modulus: GuestPtr);
    fn math_mul_mod(value: GuestPtr, multiplier: GuestPtr, modulus: GuestPtr);
    fn msg_reentrant() -> u32;
    fn msg_sender(ptr: GuestPtr);
    fn msg_value(ptr: GuestPtr);
    fn native_keccak256(input: GuestPtr, len: u32, output: GuestPtr);
    fn tx_gas_price(ptr: GuestPtr);
    fn tx_ink_price() -> u32;
    fn tx_origin(ptr: GuestPtr);
    fn pay_for_memory_grow(pages: u32);
    fn console_log_text(ptr: GuestPtr, len: u32);
    fn start_benchmark();
    fn end_benchmark();
}

fn exit_early(mut env: WasmEnvMut, status: u32) -> MaybeEscape {
    hostio!(env, exit_early(status))?;
    env.data_mut().early_exit = Some(match status {
        0 => UserOutcomeKind::Success,
        _ => UserOutcomeKind::Revert,
    });
    Err(Escape::Exit(status))
}

fn storage_flush_cache(mut env: WasmEnvMut, clear: u32) -> MaybeEscape {
    hostio!(env, storage_flush_cache(clear != 0))
}

fn call_contract(
    mut env: WasmEnvMut,
    contract: GuestPtr,
    data: GuestPtr,
    data_len: u32,
    value: GuestPtr,
    gas: u64,
    ret_len: GuestPtr,
) -> Result<u8, Escape> {
    hostio!(
        env,
        call_contract(contract, data, data_len, value, Gas(gas), ret_len)
    )
}

fn delegate_call_contract(
    mut env: WasmEnvMut,
    contract: GuestPtr,
    data: GuestPtr,
    data_len: u32,
    gas: u64,
    ret_len: GuestPtr,
) -> Result<u8, Escape> {
    hostio!(
        env,
        delegate_call_contract(contract, data, data_len, Gas(gas), ret_len)
    )
}

fn static_call_contract(
    mut env: WasmEnvMut,
    contract: GuestPtr,
    data: GuestPtr,
    data_len: u32,
    gas: u64,
    ret_len: GuestPtr,
) -> Result<u8, Escape> {
    hostio!(
        env,
        static_call_contract(contract, data, data_len, Gas(gas), ret_len)
    )
}

fn evm_gas_left(mut env: WasmEnvMut) -> Result<u64, Escape> {
    hostio!(env, evm_gas_left()).map(|gas| gas.0)
}

fn evm_ink_left(mut env: WasmEnvMut) -> Result<u64, Escape> {
    hostio!(env, evm_ink_left()).map(|ink| ink.0)
}

fn console_log<T: Into<Value>>(mut env: WasmEnvMut, value: T) -> MaybeEscape {
    hostio!(env, console_log(value))
}

fn console_tee<T: Into<Value> + Copy>(mut env: WasmEnvMut, value: T) -> Result<T, Escape> {
    hostio!(env, console_tee(value))
}

fn null_host(_: WasmEnvMut) {}

/// Builds a stylus program's import object; mirrors the native host's list.
pub(super) fn build_imports(
    store: &mut Store,
    function_env: &FunctionEnv<StylusEnv>,
    debug_funcs: bool,
) -> Imports {
    macro_rules! func {
        ($func:expr_2021) => {
            Function::new_typed_with_env(store, function_env, $func)
        };
    }

    let mut imports = Imports::new();
    macro_rules! vm_hooks {
        ($($name:ident),* $(,)?) => {
            $(imports.define("vm_hooks", stringify!($name), func!($name));)*
        };
    }
    vm_hooks![
        read_args,
        write_result,
        exit_early,
        storage_load_bytes32,
        storage_cache_bytes32,
        storage_flush_cache,
        transient_load_bytes32,
        transient_store_bytes32,
        call_contract,
        delegate_call_contract,
        static_call_contract,
        create1,
        create2,
        read_return_data,
        return_data_size,
        emit_log,
        account_balance,
        account_code,
        account_codehash,
        account_code_size,
        evm_gas_left,
        evm_ink_left,
        block_basefee,
        chainid,
        block_coinbase,
        block_gas_limit,
        block_number,
        block_timestamp,
        contract_address,
        math_div,
        math_mod,
        math_pow,
        math_add_mod,
        math_mul_mod,
        msg_reentrant,
        msg_sender,
        msg_value,
        tx_gas_price,
        tx_ink_price,
        tx_origin,
        pay_for_memory_grow,
        native_keccak256,
    ];
    if debug_funcs {
        imports.define("console", "log_txt", func!(console_log_text));
        imports.define("console", "log_i32", func!(console_log::<u32>));
        imports.define("console", "log_i64", func!(console_log::<u64>));
        imports.define("console", "log_f32", func!(console_log::<f32>));
        imports.define("console", "log_f64", func!(console_log::<f64>));
        imports.define("console", "tee_i32", func!(console_tee::<u32>));
        imports.define("console", "tee_i64", func!(console_tee::<u64>));
        imports.define("console", "tee_f32", func!(console_tee::<f32>));
        imports.define("console", "tee_f64", func!(console_tee::<f64>));
        imports.define("debug", "null_host", func!(null_host));
        imports.define("debug", "start_benchmark", func!(start_benchmark));
        imports.define("debug", "end_benchmark", func!(end_benchmark));
    }
    imports
}
