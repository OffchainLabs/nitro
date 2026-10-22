// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Fixtures for the `programs` host imports

use alloy_primitives::{Address, B256, hex};
use arbos::programs::types::{EvmData, ProgParams};
use nitro_arbutil::evm::{
    api::{EvmApiMethod, Gas, VecReader},
    req::RequestHandler,
};

/// The fixture program: loads the storage slot its calldata names and returns
/// the value, so a run makes exactly one `GetBytes32` request.
pub const ACTIVATE_FIXTURE_WAT: &str = r#"
(module
    (import "vm_hooks" "read_args" (func $read_args (param i32)))
    (import "vm_hooks" "storage_load_bytes32" (func $storage_load_bytes32 (param i32 i32)))
    (import "vm_hooks" "write_result" (func $write_result (param i32 i32)))
    (memory (export "memory") 1 1)
    (func (export "user_entrypoint") (param i32) (result i32)
        (call $read_args (i32.const 0))
        (call $storage_load_bytes32 (i32.const 0) (i32.const 32))
        (call $write_result (i32.const 32) (i32.const 32))
        (i32.const 0)))
"#;

/// Calls a contract with its own calldata and returns what the call returned.
pub const CALLER_FIXTURE_WAT: &str = r#"
(module
    (import "vm_hooks" "read_args" (func $read_args (param i32)))
    (import "vm_hooks" "call_contract"
        (func $call_contract (param i32 i32 i32 i32 i64 i32) (result i32)))
    (import "vm_hooks" "read_return_data" (func $read_return_data (param i32 i32 i32) (result i32)))
    (import "vm_hooks" "write_result" (func $write_result (param i32 i32)))
    (memory (export "memory") 1 1)
    ;; 0: calldata, 32: callee, 52: value, 84: return data length, 96: return data
    (func (export "user_entrypoint") (param $args_len i32) (result i32)
        (call $read_args (i32.const 0))
        (drop (call $call_contract
            (i32.const 32) (i32.const 0) (local.get $args_len) (i32.const 52)
            (i64.const -1) (i32.const 84)))
        (drop (call $read_return_data (i32.const 96) (i32.const 0) (i32.load (i32.const 84))))
        (call $write_result (i32.const 96) (i32.load (i32.const 84)))
        (i32.const 0)))
"#;

pub const INVALID_FIXTURE_WAT: &str = r#"
(module
    (memory (export "memory") 1 1))
"#;

/// The arguments the guest activates the fixture with; the runner test asserts
/// exactly these arrive on the host side.
pub const ACTIVATION_PARAMS: ActivationParams = ActivationParams {
    codehash: [0x41; 32],
    stylus_version: 2,
    arbos_version: 60,
    page_limit: 128,
    debug: true,
    gas: 1_000_000,
};

pub struct ActivationParams {
    /// Opaque identity label: activation embeds it in the module without
    /// validating it (it hashes the on-chain code, which activation never sees).
    pub codehash: [u8; 32],
    pub stylus_version: u16,
    pub arbos_version: u64,
    pub page_limit: u16,
    pub debug: bool,
    pub gas: u64,
}

/// The one `program_prepare` argument `ACTIVATION_PARAMS` does not supply.
pub const PREPARE_MAX_WASM_SIZE: u32 = 131_072;

/// Fixture `ProgParams`, sharing `ACTIVATION_PARAMS`'s debug mode as Go does.
pub const PROGRAM_PARAMS: ProgParams = ProgParams {
    version: 2,
    max_depth: 65_536,
    ink_price: 10_000,
    debug_mode: ACTIVATION_PARAMS.debug,
};

/// Fixture `EvmData`, each pointer-passed field with a distinctive fill.
pub const fn evm_data(module_hash: B256) -> EvmData {
    EvmData {
        arbos_version: 60,
        block_basefee: B256::new([0x60; 32]),
        chain_id: 421_614,
        block_coinbase: Address::new([0x61; 20]),
        block_gas_limit: 0x4000_0000,
        block_number: 12_345_678,
        block_timestamp: 1_700_000_000,
        contract_address: Address::new([0x62; 20]),
        module_hash,
        msg_sender: Address::new([0x63; 20]),
        msg_value: B256::new([0x64; 32]),
        tx_gas_price: B256::new([0x65; 32]),
        tx_origin: Address::new([0x66; 20]),
        reentrant: 1,
        cached: false,
        tracing: false,
        storage_cache_limit: 0,
    }
}

/// Fixture arguments for `programs.new_program`.
pub const NEW_PROGRAM_PARAMS: NewProgramParams = NewProgramParams {
    calldata: b"arb-replay new_program calldata!",
    gas: 654_321,
};

pub struct NewProgramParams {
    pub calldata: &'static [u8; 32],
    pub gas: u64,
}

/// Fixture arguments for `programs.set_response`.
pub const SET_RESPONSE_PARAMS: SetResponseParams = SetResponseParams {
    gas: 4_242,
    result: b"arb-replay set_response result!!",
    raw_data: b"arb-replay set_response raw data",
};

pub struct SetResponseParams {
    pub gas: u64,
    pub result: &'static [u8; 32],
    pub raw_data: &'static [u8],
}

/// Echoes every request and answers each with the fixture response.
impl RequestHandler<VecReader> for SetResponseParams {
    fn request(
        &mut self,
        method: EvmApiMethod,
        data: impl AsRef<[u8]>,
    ) -> (Vec<u8>, VecReader, Gas) {
        println!(
            "arb-replay stylus request: {method:?} {}",
            hex::encode(data.as_ref())
        );
        (
            self.result.to_vec(),
            VecReader::new(self.raw_data.to_vec()),
            Gas(self.gas),
        )
    }
}

pub fn parse_contract_call(request: &[u8]) -> (&[u8], u64) {
    // contract (20), value (32), gas left (8), then the gas requested
    let (gas, calldata) = request[60..].split_at(8);
    (calldata, u64::from_be_bytes(gas.try_into().unwrap()))
}

pub fn contract_call_response(
    gas: u64,
    gas_left: u64,
    status: u8,
    output: Vec<u8>,
) -> (Vec<u8>, VecReader, Gas) {
    (
        vec![status],
        VecReader::new(output),
        Gas(gas.saturating_sub(gas_left)),
    )
}
