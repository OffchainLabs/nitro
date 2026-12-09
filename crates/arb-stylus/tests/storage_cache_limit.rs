// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Storage-cache behavior through the full native stack: a real
//! `StylusEvmApi` over a mock journal, driven by WASM programs through the
//! real host imports and `run_main`.
//!
//! Pins the cache-slot cap (`storage_cache_limit`) end to end — exceeding it
//! on the write or read path must surface as
//! `UserOutcome::StorageCacheLimitExceeded` (Go's status 6), not a generic
//! `Failure` or `OutOfInk` — plus the replay-critical uncapped mode (limit 0)
//! and the deterministic, key-sorted flush order.

#[cfg(target_arch = "x86_64")]
#[unsafe(no_mangle)]
#[allow(clippy::missing_safety_doc)]
pub unsafe extern "C" fn __rust_probestack() {}

mod common;

use alloy_primitives::{Address, U256};
use arb_stylus::{
    Ink, StylusEvmApi,
    config::{StylusConfig, compile_config},
    evm_api_impl::{JournalAccess, StylusFrame},
    native::NativeInstance,
    run::RunProgram,
};
use arbos::programs::types::UserOutcome;
use common::MockJournal;
use revm::primitives::eip170::MAX_CODE_SIZE;

const SEED_INK: u64 = 1 << 40;
const ARBOS_VERSION: u64 = 60;

/// Caches `args_len` distinct slots via `storage_cache_bytes32`, keys
/// descending (`args_len - i` in the key's last byte, so a sorted flush is
/// distinguishable from insertion order), then returns success.
const WAT_CACHE_SLOTS: &str = r#"
(module
    (import "vm_hooks" "storage_cache_bytes32" (func $cache (param i32 i32)))
    (memory (export "memory") 1 1)
    (func (export "user_entrypoint") (param $args_len i32) (result i32)
        (local $i i32)
        (block $done
            (loop $more
                (br_if $done (i32.ge_u (local.get $i) (local.get $args_len)))
                (i32.store8 (i32.const 31)
                    (i32.sub (local.get $args_len) (local.get $i)))
                (call $cache
                    (i32.const 0)   ;; key_ptr
                    (i32.const 32)) ;; value_ptr
                (local.set $i (i32.add (local.get $i) (i32.const 1)))
                (br $more)))
        (i32.const 0)))
"#;

/// Same loop over `storage_load_bytes32` (the read path caches slots too).
const WAT_LOAD_SLOTS: &str = r#"
(module
    (import "vm_hooks" "storage_load_bytes32" (func $load (param i32 i32)))
    (memory (export "memory") 1 1)
    (func (export "user_entrypoint") (param $args_len i32) (result i32)
        (local $i i32)
        (block $done
            (loop $more
                (br_if $done (i32.ge_u (local.get $i) (local.get $args_len)))
                (i32.store8 (i32.const 31)
                    (i32.sub (local.get $args_len) (local.get $i)))
                (call $load
                    (i32.const 0)   ;; key_ptr
                    (i32.const 32)) ;; dest_ptr
                (local.set $i (i32.add (local.get $i) (i32.const 1)))
                (br $more)))
        (i32.const 0)))
"#;

/// `WAT_CACHE_SLOTS` followed by `storage_flush_cache(0)`.
const WAT_CACHE_THEN_FLUSH: &str = r#"
(module
    (import "vm_hooks" "storage_cache_bytes32" (func $cache (param i32 i32)))
    (import "vm_hooks" "storage_flush_cache" (func $flush (param i32)))
    (memory (export "memory") 1 1)
    (func (export "user_entrypoint") (param $args_len i32) (result i32)
        (local $i i32)
        (block $done
            (loop $more
                (br_if $done (i32.ge_u (local.get $i) (local.get $args_len)))
                (i32.store8 (i32.const 31)
                    (i32.sub (local.get $args_len) (local.get $i)))
                (call $cache
                    (i32.const 0)   ;; key_ptr
                    (i32.const 32)) ;; value_ptr
                (local.set $i (i32.add (local.get $i) (i32.const 1)))
                (br $more)))
        (call $flush (i32.const 0))
        (i32.const 0)))
"#;

/// Run `wat` touching `slots` distinct storage slots against a fresh
/// `StylusEvmApi` capped at `limit` over `journal`.
fn run(wat: &str, slots: usize, limit: u32, journal: &mut MockJournal) -> UserOutcome {
    let compile = compile_config(1, true).expect("compile config v1");
    let config = StylusConfig::default();
    let wasm = wat::parse_str(wat).expect("wat compiles");

    // SAFETY: `journal` outlives `native` (dropped when this function
    // returns) and nothing else touches it while the program runs.
    let evm_api = unsafe {
        StylusEvmApi::from_journal(
            journal as &mut dyn JournalAccess,
            StylusFrame {
                address: Address::ZERO,
                caller: Address::ZERO,
                call_value: U256::ZERO,
                read_only: false,
                arbos_version: ARBOS_VERSION,
                storage_cache_limit: limit,
                code_size_limit: MAX_CODE_SIZE,
            },
            std::ptr::null_mut(),
            std::ptr::null(),
            None,
            None,
        )
    };

    let mut native = NativeInstance::from_bytes(
        &wasm,
        evm_api,
        common::evm_data_stub(ARBOS_VERSION),
        &compile,
        config,
    )
    .expect("instantiate");

    native
        .run_main(&vec![0u8; slots], config, Ink(SEED_INK))
        .expect("run_main")
}

fn run_fresh(wat: &str, slots: usize, limit: u32) -> UserOutcome {
    run(wat, slots, limit, &mut MockJournal::default())
}

#[test]
fn exceeding_the_cap_on_write_is_a_distinct_outcome() {
    assert_eq!(
        run_fresh(WAT_CACHE_SLOTS, 4, 3),
        UserOutcome::StorageCacheLimitExceeded,
        "hitting the slot cap must surface as StorageCacheLimitExceeded"
    );
}

#[test]
fn exceeding_the_cap_on_read_is_a_distinct_outcome() {
    assert_eq!(
        run_fresh(WAT_LOAD_SLOTS, 4, 3),
        UserOutcome::StorageCacheLimitExceeded,
        "loads cache slots too, so the cap must also trip on the read path"
    );
}

#[test]
fn filling_up_to_the_cap_succeeds() {
    assert_eq!(run_fresh(WAT_CACHE_SLOTS, 3, 3), UserOutcome::Success);
}

#[test]
fn zero_limit_is_uncapped() {
    // Replay parity: on-chain execution passes 0 (Go's
    // `stylusStorageCacheLimit` for non-sequencing run modes).
    assert_eq!(run_fresh(WAT_CACHE_SLOTS, 200, 0), UserOutcome::Success);
}

#[test]
fn flush_writes_dirty_slots_in_key_order() {
    let mut journal = MockJournal::default();
    assert_eq!(
        run(WAT_CACHE_THEN_FLUSH, 5, 0, &mut journal),
        UserOutcome::Success
    );

    // The program cached keys 5,4,3,2,1; the journal must see the sorted
    // order — a partial out-of-gas flush writes a deterministic prefix.
    let expected: Vec<U256> = (1..=5u64).map(U256::from).collect();
    assert_eq!(journal.sstores, expected);
}
