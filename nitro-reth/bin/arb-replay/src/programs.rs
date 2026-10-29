// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Fixtures for the `programs` host imports

use alloy_primitives::{Address, B256, U256};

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

/// Calls the contract at calldata bytes 32..52 with its whole calldata, and
/// returns what the call returned, reverting if it did.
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
        (local $status i32)
        (call $read_args (i32.const 0))
        (local.set $status (call $call_contract
            (i32.const 32) (i32.const 0) (local.get $args_len) (i32.const 52)
            (i64.const -1) (i32.const 84)))
        (drop (call $read_return_data (i32.const 96) (i32.const 0) (i32.load (i32.const 84))))
        (call $write_result (i32.const 96) (i32.load (i32.const 84)))
        (local.get $status)))
"#;

pub const INVALID_FIXTURE_WAT: &str = r#"
(module
    (memory (export "memory") 1 1))
"#;

pub const CALLEE: Address = Address::repeat_byte(0x5a);
pub const CALLER: Address = Address::repeat_byte(0x5b);
pub const INVALID: Address = Address::repeat_byte(0x5c);
pub const SLOT: B256 = B256::repeat_byte(0x01);
pub const SLOT_VALUE: B256 = B256::repeat_byte(0x42);

/// Each fixture program as wasm, at its address.
pub fn stylus_programs() -> [(Address, Vec<u8>, Vec<(B256, U256)>); 3] {
    let wasm = |wat| wat::parse_str(wat).expect("compile fixture wat");
    [
        (
            CALLEE,
            wasm(ACTIVATE_FIXTURE_WAT),
            vec![(SLOT, SLOT_VALUE.into())],
        ),
        (CALLER, wasm(CALLER_FIXTURE_WAT), vec![]),
        (INVALID, wasm(INVALID_FIXTURE_WAT), vec![]),
    ]
}
